package model

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/charmbracelet/crush/internal/history"
)

// rewindFileOps is the minimal interface revertFileChanges needs.
// Both workspace.Workspace (TUI) and a cmd-level adapter can satisfy it.
type rewindFileOps interface {
	ListSessionHistory(ctx context.Context, sessionID string) ([]history.File, error)
	DeleteSessionFilesFromMessageTime(ctx context.Context, sessionID string, cutoffTime int64) error
	FileTrackerDeleteReadFilesCreatedAfter(ctx context.Context, sessionID string, cutoffTime int64) error
}

// RevertFileChanges reverts all file changes made at or after the given cutoff timestamp.
// It uses file version history to determine what to restore or delete.
//
// Files where ALL versions were created at or after the cutoff (i.e. the file
// was entirely produced by the messages being rewound) are deleted from disk.
// Files with history before the cutoff are restored to the latest pre-cutoff version.
// Files modified by the user after the agent are skipped safely.
func RevertFileChanges(ctx context.Context, ops rewindFileOps, sessionID string, cutoffTime int64) error {
	// Get all file versions for the session
	files, err := ops.ListSessionHistory(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("list session history: %w", err)
	}

	// If no files were touched, nothing to do — not an error.
	if len(files) == 0 {
		if err := ops.FileTrackerDeleteReadFilesCreatedAfter(ctx, sessionID, cutoffTime); err != nil {
			return fmt.Errorf("cleanup read files: %w", err)
		}
		return nil
	}

	type fileVersion struct {
		path    string
		content string
		version int64
	}

	allGrouped := make(map[string][]fileVersion)
	for _, f := range files {
		allGrouped[f.Path] = append(allGrouped[f.Path], fileVersion{
			path:    f.Path,
			content: f.Content,
			version: f.Version,
		})
	}

	hasPreCutoff := make(map[string]bool)
	preCutoffVersions := make(map[string][]fileVersion)
	for _, f := range files {
		if f.CreatedAt < cutoffTime {
			hasPreCutoff[f.Path] = true
			preCutoffVersions[f.Path] = append(preCutoffVersions[f.Path], fileVersion{
				path:    f.Path,
				content: f.Content,
				version: f.Version,
			})
		}
	}

	var revertErrors []string
	var skippedFiles []string
	changedCount := 0

	for path := range allGrouped {
		if !hasPreCutoff[path] {
			if _, readErr := os.ReadFile(path); readErr == nil {
				if err := os.Remove(path); err != nil {
					revertErrors = append(revertErrors, fmt.Sprintf("remove %s: %v", path, err))
				} else {
					changedCount++
				}
			}
			continue
		}

		versions := preCutoffVersions[path]
		if len(versions) == 0 {
			continue
		}

		targetVersion := versions[len(versions)-1]

		currentContent, readErr := os.ReadFile(path)
		if readErr != nil {
			continue
		}

		if string(currentContent) != targetVersion.content {
			skippedFiles = append(skippedFiles, path)
			continue
		}

		if err := os.WriteFile(path, []byte(targetVersion.content), 0644); err != nil {
			revertErrors = append(revertErrors, fmt.Sprintf("write %s: %v", path, err))
		} else {
			changedCount++
		}
	}

	if err := ops.DeleteSessionFilesFromMessageTime(ctx, sessionID, cutoffTime); err != nil {
		revertErrors = append(revertErrors, fmt.Sprintf("cleanup history: %v", err))
	}

	if err := ops.FileTrackerDeleteReadFilesCreatedAfter(ctx, sessionID, cutoffTime); err != nil {
		revertErrors = append(revertErrors, fmt.Sprintf("cleanup read files: %v", err))
	}

	if len(revertErrors) > 0 {
		return fmt.Errorf("revert errors: %s", strings.Join(revertErrors, "; "))
	}

	if changedCount == 0 && len(skippedFiles) > 0 {
		return fmt.Errorf("files skipped (modified by user): %s", strings.Join(skippedFiles, "; "))
	}

	return nil
}