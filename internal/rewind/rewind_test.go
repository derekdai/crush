package rewind

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/charmbracelet/crush/internal/db"
	"github.com/charmbracelet/crush/internal/filetracker"
	"github.com/charmbracelet/crush/internal/history"
	"github.com/charmbracelet/crush/internal/message"
	"github.com/charmbracelet/crush/internal/session"
)

// testOps adapts sessionServices to the Ops interface for testing.
type testOps struct {
	history     history.Service
	filetracker filetracker.Service
}

func (r *testOps) ListSessionHistory(ctx context.Context, sessionID string) ([]history.File, error) {
	return r.history.ListBySession(ctx, sessionID)
}

func (r *testOps) DeleteFileVersionsByMessageID(ctx context.Context, sessionID, messageID string) error {
	return r.history.DeleteFileVersionsByMessageID(ctx, sessionID, messageID)
}

func (r *testOps) FileTrackerDeleteReadFilesCreatedAfter(ctx context.Context, sessionID string, cutoffTime int64) error {
	return r.filetracker.DeleteReadFilesCreatedAfter(ctx, sessionID, cutoffTime)
}

// setupRewindTest creates the common services and session for rewind tests.
func setupRewindTest(t *testing.T) (context.Context, *sessionServices, string, string, func()) {
	t.Helper()
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), ".crush")
	os.MkdirAll(dataDir, 0o755)

	conn, err := db.Connect(ctx, dataDir)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}

	q := db.New(conn)
	svc := &sessionServices{
		sessions:    session.NewService(q, conn),
		messages:    message.NewService(q),
		history:     history.NewService(q, conn),
		filetracker: filetracker.NewService(q),
	}

	sess, err := svc.sessions.Create(ctx, "test rewind")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}

	helloPath := filepath.Join(t.TempDir(), "hello.txt")

	cleanup := func() {
		db.Release(dataDir)
	}

	return ctx, svc, sess.ID, helloPath, cleanup
}

// sessionServices groups the services needed for rewind testing.
type sessionServices struct {
	sessions    session.Service
	messages    message.Service
	history     history.Service
	filetracker filetracker.Service
}

// writeFile simulates a model "write" tool call: writes content to disk, creates
// version history linked to an assistant message, and returns the message.
func writeFile(t *testing.T, ctx context.Context, msgSvc message.Service, histSvc history.Service, helloPath, sessID, content string) message.Message {
	t.Helper()
	if err := os.WriteFile(helloPath, []byte(content), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}

	asstMsg, err := msgSvc.Create(ctx, sessID, message.CreateMessageParams{
		Role:  message.Assistant,
		Parts: []message.ContentPart{message.TextContent{Text: "wrote " + content}},
	})
	if err != nil {
		t.Fatalf("create asst msg: %v", err)
	}

	_, histErr := histSvc.GetByPathAndSession(ctx, helloPath, sessID)
	isNewFile := false
	if histErr != nil {
		_, err = histSvc.Create(ctx, sessID, helloPath, "")
		if err != nil {
			t.Fatalf("create history: %v", err)
		}
		isNewFile = true
	}

	_, err = histSvc.CreateVersionWithMessage(ctx, sessID, helloPath, content, asstMsg.ID, isNewFile)
	if err != nil {
		t.Fatalf("create version: %v", err)
	}

	return asstMsg
}

// rewindAt rewinds the session to the given target message with mode both.
func rewindAt(t *testing.T, ctx context.Context, msgSvc message.Service, histSvc history.Service, ftSvc filetracker.Service, sessID string, targetMsg message.Message) {
	t.Helper()

	allMsgs, err := msgSvc.List(ctx, sessID)
	if err != nil {
		t.Fatalf("list messages: %v", err)
	}

	ops := &testOps{
		history:     histSvc,
		filetracker: ftSvc,
	}
	removedIDs := BuildRemovedMsgIDs(allMsgs, targetMsg.ID)
	if err := RevertFileChanges(ctx, ops, sessID, removedIDs); err != nil {
		t.Fatalf("revert file changes: %v", err)
	}

	if _, err := msgSvc.DeleteFrom(ctx, sessID, targetMsg.ID); err != nil {
		t.Fatalf("delete messages: %v", err)
	}
}

// assertFileContent checks that the given file exists with the expected content.
func assertFileContent(t *testing.T, path, expected string) {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Errorf("file should exist but got error: %v", err)
		return
	}
	if string(content) != expected {
		t.Errorf("file content = %q, want %q", string(content), expected)
	}
}

// assertFileDeleted checks that the file no longer exists on disk.
func assertFileDeleted(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("file should not exist, but stat err = %v", err)
	}
}

// TestRewindRoundtrip tests the full multistep scenario:
// 1. Write "hello" to hello.txt
// 2. Write "world" to hello.txt
// 3. Rewind msg2 → hello.txt content = "hello"
// 4. Rewind msg1 → hello.txt deleted
func TestRewindRoundtrip(t *testing.T) {
	ctx, svc, sessID, helloPath, cleanup := setupRewindTest(t)
	defer cleanup()

	msg1 := writeFile(t, ctx, svc.messages, svc.history, helloPath, sessID, "hello")
	msg2 := writeFile(t, ctx, svc.messages, svc.history, helloPath, sessID, "world")

	// First rewind: back to "hello"
	rewindAt(t, ctx, svc.messages, svc.history, svc.filetracker, sessID, msg2)
	assertFileContent(t, helloPath, "hello")

	// Second rewind: delete the new file entirely (rewind before creation)
	rewindAt(t, ctx, svc.messages, svc.history, svc.filetracker, sessID, msg1)
	assertFileDeleted(t, helloPath)
}

// TestRewindSingleWriteThenDelete tests writing once and rewinding fully:
// 1. Write "hello" to hello.txt (new file)
// 2. Rewind msg1 → hello.txt deleted
func TestRewindSingleWriteThenDelete(t *testing.T) {
	ctx, svc, sessID, helloPath, cleanup := setupRewindTest(t)
	defer cleanup()

	msg1 := writeFile(t, ctx, svc.messages, svc.history, helloPath, sessID, "hello")

	rewindAt(t, ctx, svc.messages, svc.history, svc.filetracker, sessID, msg1)
	assertFileDeleted(t, helloPath)
}

// TestRewindEditExistingFile tests reverting content from an already existing file.
// 1. Pre-populate hello.txt with "original"
// 2. Write "modified" via agent (simulate history creation with old content)
// 3. Rewind → hello.txt content = "original"
func TestRewindEditExistingFile(t *testing.T) {
	ctx, svc, sessID, helloPath, cleanup := setupRewindTest(t)
	defer cleanup()

	// Pre-populate the file before any agent action
	if err := os.WriteFile(helloPath, []byte("original"), 0o644); err != nil {
		t.Fatalf("write original file: %v", err)
	}

	// Agent "reads" the file: create initial version with the old content
	_, err := svc.history.Create(ctx, sessID, helloPath, "original")
	if err != nil {
		t.Fatalf("create history: %v", err)
	}

	// Agent writes new content
	msg1 := writeFile(t, ctx, svc.messages, svc.history, helloPath, sessID, "modified")

	// Rewind
	rewindAt(t, ctx, svc.messages, svc.history, svc.filetracker, sessID, msg1)
	assertFileContent(t, helloPath, "original")
}