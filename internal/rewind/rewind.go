// Package rewind provides the core logic for rewinding file changes in a
// session. It is used by both the TUI and CLI frontends.
package rewind

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/charmbracelet/crush/internal/history"
	"github.com/charmbracelet/crush/internal/message"
)

// Ops is the minimal interface RevertFileChanges needs.
type Ops interface {
	ListSessionHistory(ctx context.Context, sessionID string) ([]history.File, error)
	DeleteFileVersionsByMessageID(ctx context.Context, sessionID, messageID string) error
	FileTrackerDeleteReadFilesCreatedAfter(ctx context.Context, sessionID string, cutoffTime int64) error
}

// RevertFileChanges reverts all file changes associated with the given
// message IDs (and any messages after them). It uses file version MessageID
// linkage to determine what to restore or delete — NOT timestamps, because
// SQLite's strftime('%s','now') only has second precision and everything in one
// session can share the same second.
//
// For each file:
//   - If all agent-linked versions (MessageID != "") are in removedMsgIDs,
//     the file should be removed from disk if it was created by the agent
//     (initial MessageID="" version has empty content), or restored to the
//     initial pre-session content if the file existed before the session.
//   - If any agent-linked version survives (MessageID not in removedMsgIDs),
//     the file is restored to the latest surviving version.
//   - Files modified by the user after the last agent write are skipped safely.
func RevertFileChanges(ctx context.Context, ops Ops, sessionID string, removedMsgIDs map[string]bool) error {
	files, err := ops.ListSessionHistory(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("list session history: %w", err)
	}
	if len(files) == 0 {
		return nil
	}

	allGrouped := groupByPath(files)
	diskStates := readDiskStates(allGrouped)
	survivingVersions, hasSurviving := computeSurviving(files, removedMsgIDs)

	changedCount, skippedFiles, revertErrors := applyFileActions(allGrouped, diskStates, survivingVersions, hasSurviving)

	// Clean up DB history: delete all file versions linked to removed messages.
	for msgID := range removedMsgIDs {
		if err := ops.DeleteFileVersionsByMessageID(ctx, sessionID, msgID); err != nil {
			revertErrors = append(revertErrors, fmt.Sprintf("cleanup history for %s: %v", msgID, err))
		}
	}

	// Clean up read_files records for the rewound portion of the session.
	// Use the earliest file timestamp among removed versions as the cutoff.
	minCreatedAt := minRemovedCreatedAt(files, removedMsgIDs)
	if minCreatedAt > 0 {
		if err := ops.FileTrackerDeleteReadFilesCreatedAfter(ctx, sessionID, minCreatedAt); err != nil {
			revertErrors = append(revertErrors, fmt.Sprintf("cleanup read files: %v", err))
		}
	}

	if len(revertErrors) > 0 {
		return fmt.Errorf("revert errors: %s", strings.Join(revertErrors, "; "))
	}

	if changedCount == 0 && len(skippedFiles) > 0 {
		return fmt.Errorf("files skipped (modified by user): %s", strings.Join(skippedFiles, "; "))
	}

	return nil
}

type fileVersion struct {
	content   string
	messageID string
}

type diskState struct {
	content string
	exists  bool
}

// groupByPath groups file versions by path, preserving original ordering.
func groupByPath(files []history.File) map[string][]fileVersion {
	grouped := make(map[string][]fileVersion)
	for _, f := range files {
		grouped[f.Path] = append(grouped[f.Path], fileVersion{
			content:   f.Content,
			messageID: f.MessageID,
		})
	}
	return grouped
}

// computeSurviving separates versions that survive (MessageID not in removedMsgIDs).
func computeSurviving(files []history.File, removedMsgIDs map[string]bool) (surviving map[string][]fileVersion, hasSurviving map[string]bool) {
	surviving = make(map[string][]fileVersion)
	hasSurviving = make(map[string]bool)
	for _, f := range files {
		if f.MessageID != "" && !removedMsgIDs[f.MessageID] {
			hasSurviving[f.Path] = true
			surviving[f.Path] = append(surviving[f.Path], fileVersion{
				content: f.Content,
			})
		}
	}
	return
}

// readDiskStates reads the current disk state for all referenced file paths.
func readDiskStates(grouped map[string][]fileVersion) map[string]diskState {
	states := make(map[string]diskState)
	for path := range grouped {
		data, err := os.ReadFile(path)
		if err != nil {
			states[path] = diskState{exists: false}
		} else {
			states[path] = diskState{content: string(data), exists: true}
		}
	}
	return states
}


// applyFileActions executes the file actions on disk and returns counts.
func applyFileActions(allGrouped map[string][]fileVersion, diskStates map[string]diskState, survivingVersions map[string][]fileVersion, hasSurvivingAgentVersion map[string]bool) (changedCount int, skippedFiles, revertErrors []string) {
	for path, allVers := range allGrouped {
		disk := diskStates[path]
		if !hasSurvivingAgentVersion[path] {
			initialContent := ""
			for _, v := range allVers {
				if v.messageID == "" {
					initialContent = v.content
					break
				}
			}
			if initialContent != "" {
				if disk.exists && disk.content != initialContent {
					if err := os.WriteFile(path, []byte(initialContent), 0644); err != nil {
						revertErrors = append(revertErrors, fmt.Sprintf("write %s: %v", path, err))
					} else {
						changedCount++
					}
				}
			} else {
				if disk.exists {
					if err := os.Remove(path); err != nil {
						revertErrors = append(revertErrors, fmt.Sprintf("remove %s: %v", path, err))
					} else {
						changedCount++
					}
				}
			}
			continue
		}

		versions := survivingVersions[path]
		targetVersion := versions[len(versions)-1]

		if !disk.exists {
			continue
		}

		lastAgentContent := ""
		for i := len(allVers) - 1; i >= 0; i-- {
			if allVers[i].messageID != "" {
				lastAgentContent = allVers[i].content
				break
			}
		}
		if disk.content != lastAgentContent {
			skippedFiles = append(skippedFiles, path)
			continue
		}

		if disk.content == targetVersion.content {
			continue
		}

		if err := os.WriteFile(path, []byte(targetVersion.content), 0644); err != nil {
			revertErrors = append(revertErrors, fmt.Sprintf("write %s: %v", path, err))
		} else {
			changedCount++
		}
	}
	return
}

// minRemovedCreatedAt finds the earliest CreatedAt among files linked to removed messages.
func minRemovedCreatedAt(files []history.File, removedMsgIDs map[string]bool) int64 {
	var minCreatedAt int64
	for _, f := range files {
		if removedMsgIDs[f.MessageID] {
			if minCreatedAt == 0 || f.CreatedAt < minCreatedAt {
				minCreatedAt = f.CreatedAt
			}
		}
	}
	return minCreatedAt
}

// BuildRemovedMsgIDs returns the set of message IDs that will be removed
// when rewinding to the target message (target and all messages after it).
// msgs must be ordered by CreatedAt ascending (the order returned by
// ListMessages). Position-based matching is used because CreatedAt has
// only second precision — multiple messages may share the same timestamp.
func BuildRemovedMsgIDs(msgs []message.Message, targetMsgID string) map[string]bool {
	removed := make(map[string]bool)
	foundTarget := false
	for _, m := range msgs {
		if m.ID == targetMsgID {
			foundTarget = true
		}
		if foundTarget {
			removed[m.ID] = true
		}
	}
	return removed
}