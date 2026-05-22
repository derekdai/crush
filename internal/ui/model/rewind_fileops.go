package model

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/charmbracelet/crush/internal/history"
	"github.com/charmbracelet/crush/internal/message"
)

// rewindFileOps is the minimal interface revertFileChanges needs.
// Both workspace.Workspace (TUI) and a cmd-level adapter can satisfy it.
type rewindFileOps interface {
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
func RevertFileChanges(ctx context.Context, ops rewindFileOps, sessionID string, removedMsgIDs map[string]bool) error {
	files, err := ops.ListSessionHistory(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("list session history: %w", err)
	}

	if len(files) == 0 {
		return nil
	}

	// Group versions by path, preserving the original ordering (version ASC).
	type fileVersion struct {
		content   string
		messageID string
	}

	allGrouped := make(map[string][]fileVersion)
	for _, f := range files {
		allGrouped[f.Path] = append(allGrouped[f.Path], fileVersion{
			content:   f.Content,
			messageID: f.MessageID,
		})
	}

	// Collect surviving versions.
	// A version "survives" if its MessageID is NOT in the set of removed messages.
	survivingVersions := make(map[string][]fileVersion)
	hasSurvivingAgentVersion := make(map[string]bool)
	for _, f := range files {
		if f.MessageID != "" && !removedMsgIDs[f.MessageID] {
			hasSurvivingAgentVersion[f.Path] = true
			survivingVersions[f.Path] = append(survivingVersions[f.Path], fileVersion{
				content: f.Content,
			})
		}
	}

	// Collect files with content on disk before doing any modifications,
	// so we can report which were actually skipped vs unchanged.
	type diskState struct {
		content string
		exists  bool
	}
	diskStates := make(map[string]diskState)
	for path := range allGrouped {
		data, err := os.ReadFile(path)
		if err != nil {
			diskStates[path] = diskState{exists: false}
		} else {
			diskStates[path] = diskState{content: string(data), exists: true}
		}
	}

	var revertErrors []string
	var skippedFiles []string
	changedCount := 0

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

	// Clean up DB history: delete all file versions linked to removed messages.
	for msgID := range removedMsgIDs {
		if err := ops.DeleteFileVersionsByMessageID(ctx, sessionID, msgID); err != nil {
			revertErrors = append(revertErrors, fmt.Sprintf("cleanup history for %s: %v", msgID, err))
		}
	}

	// Clean up read_files records for the rewound portion of the session.
	// Use the earliest file timestamp among removed versions as the cutoff.
	var minCreatedAt int64
	for _, f := range files {
		if removedMsgIDs[f.MessageID] {
			if minCreatedAt == 0 || f.CreatedAt < minCreatedAt {
				minCreatedAt = f.CreatedAt
			}
		}
	}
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

// BuildRemovedMsgIDs returns the set of message IDs that will be removed
// when rewinding to the target message (target and all messages after it).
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
