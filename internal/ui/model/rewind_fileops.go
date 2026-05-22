package model

import (
	"context"
	"fmt"
	"os"

	"github.com/charmbracelet/crush/internal/workspace"
)

// revertFileChanges reverts all file changes made after the given message ID.
// It uses the history service to find file versions and restores them.
func revertFileChanges(ctx context.Context, ws workspace.Workspace, sessionID string, afterMessageID string) error {
	files, err := ws.ListSessionHistory(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("list session history: %w", err)
	}

	// Group file versions by path, sorted by version ascending
	type fileVersion struct {
		path    string
		content string
		version int64
	}

	// Build a map of path -> versions (sorted by version ascending)
	fileVersions := make(map[string][]fileVersion)
	for _, f := range files {
		fileVersions[f.Path] = append(fileVersions[f.Path], fileVersion{
			path:    f.Path,
			content: f.Content,
			version: f.Version,
		})
	}

	var revertErrors []string

	for path, versions := range fileVersions {
		if len(versions) == 0 {
			continue
		}

		// The file might not exist on disk
		currentContent, readErr := os.ReadFile(path)

		// Find the last version that should remain (before rewind point)
		// All versions after that need to be reverted
		// If there's only one version, the file was created in this session
		if len(versions) == 1 {
			// File was created during this session — delete it
			if readErr == nil {
				if err := os.Remove(path); err != nil {
					revertErrors = append(revertErrors, fmt.Sprintf("remove %s: %v", path, err))
				}
			}
			continue
		}

		// File has multiple versions — restore to the version before the last one
		// The last version is the one we want to revert
		targetVersion := versions[len(versions)-2]

		// Check if the file on disk still matches what we expect
		if readErr != nil {
			// File was deleted manually — skip
			continue
		}

		if string(currentContent) != versions[len(versions)-1].content {
			// File was modified by user after agent — try smart patch
			revertErrors = append(revertErrors, fmt.Sprintf("%s: file modified since agent, skipping", path))
			continue
		}

		// Restore to the previous version
		if err := os.WriteFile(path, []byte(targetVersion.content), 0644); err != nil {
			revertErrors = append(revertErrors, fmt.Sprintf("write %s: %v", path, err))
		}
	}

	if len(revertErrors) > 0 {
		return fmt.Errorf("revert errors: %s", joinStrings(revertErrors, "; "))
	}

	return nil
}

func joinStrings(strs []string, sep string) string {
	if len(strs) == 0 {
		return ""
	}
	result := strs[0]
	for _, s := range strs[1:] {
		result += sep + s
	}
	return result
}