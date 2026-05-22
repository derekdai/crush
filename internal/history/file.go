package history

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/charmbracelet/crush/internal/db"
	"github.com/charmbracelet/crush/internal/pubsub"
	"github.com/google/uuid"
)

const (
	InitialVersion = 0
)

type File struct {
	ID        string
	SessionID string
	Path      string
	Content   string
	Version   int64
	MessageID string
	IsNew     bool
	CreatedAt int64
	UpdatedAt int64
}

// Service manages file versions and history for sessions.
type Service interface {
	pubsub.Subscriber[File]
	Create(ctx context.Context, sessionID, path, content string) (File, error)

	// CreateVersion creates a new version of a file.
	CreateVersion(ctx context.Context, sessionID, path, content string) (File, error)

	// CreateVersionWithMessage creates a new version of a file linked to a message.
	CreateVersionWithMessage(ctx context.Context, sessionID, path, content, messageID string, isNew bool) (File, error)

	Get(ctx context.Context, id string) (File, error)
	GetByPathAndSession(ctx context.Context, path, sessionID string) (File, error)
	ListBySession(ctx context.Context, sessionID string) ([]File, error)
	ListLatestSessionFiles(ctx context.Context, sessionID string) ([]File, error)
	Delete(ctx context.Context, id string) error
	DeleteSessionFiles(ctx context.Context, sessionID string) error

	// ListBySessionBeforeMessage returns file versions before a given message.
	ListBySessionBeforeMessage(ctx context.Context, sessionID, beforeMessageID string) ([]File, error)

	// DeleteSessionFilesFromMessage deletes file versions from a message onward.
	DeleteSessionFilesFromMessage(ctx context.Context, sessionID, fromMessageID string) error

	// DeleteSessionFilesCreatedAfter deletes file versions created at or after the given timestamp.
	DeleteSessionFilesCreatedAfter(ctx context.Context, sessionID string, cutoffTime int64) error

	// DeleteFileVersionsByMessageID deletes all file versions linked to a specific message ID.
	DeleteFileVersionsByMessageID(ctx context.Context, sessionID, messageID string) error
}

type service struct {
	*pubsub.Broker[File]
	db *sql.DB
	q  *db.Queries
}

func NewService(q *db.Queries, db *sql.DB) Service {
	return &service{
		Broker: pubsub.NewBroker[File](),
		q:      q,
		db:     db,
	}
}

func (s *service) Create(ctx context.Context, sessionID, path, content string) (File, error) {
	return s.createWithVersionFull(ctx, sessionID, path, content, InitialVersion, "", false)
}

// CreateVersion creates a new version of a file with auto-incremented version
// number. If no previous versions exist for the path, it creates the initial
// version. The provided content is stored as the new version.
func (s *service) CreateVersion(ctx context.Context, sessionID, path, content string) (File, error) {
	return s.CreateVersionWithMessage(ctx, sessionID, path, content, "", false)
}

// CreateVersionWithMessage creates a new version linked to a message.
func (s *service) CreateVersionWithMessage(ctx context.Context, sessionID, path, content, messageID string, isNew bool) (File, error) {
	// Get the latest version for this path
	files, err := s.q.ListFilesByPath(ctx, path)
	if err != nil {
		return File{}, err
	}

	if len(files) == 0 {
		return s.createWithVersionFull(ctx, sessionID, path, content, InitialVersion, messageID, isNew)
	}

	// Get the latest version
	latestFile := files[0] // Files are ordered by version DESC, created_at DESC
	nextVersion := latestFile.Version + 1

	return s.createWithVersionFull(ctx, sessionID, path, content, nextVersion, messageID, isNew)
}

func (s *service) createWithVersionFull(ctx context.Context, sessionID, path, content string, version int64, messageID string, isNew bool) (File, error) {
	// Maximum number of retries for transaction conflicts
	const maxRetries = 3
	var file File
	var err error

	var msgID sql.NullString
	if messageID != "" {
		msgID = sql.NullString{String: messageID, Valid: true}
	}

	var isNewInt int64
	if isNew {
		isNewInt = 1
	}

	// Retry loop for transaction conflicts
	for attempt := range maxRetries {
		// Start a transaction
		tx, txErr := s.db.BeginTx(ctx, nil)
		if txErr != nil {
			return File{}, fmt.Errorf("failed to begin transaction: %w", txErr)
		}

		// Create a new queries instance with the transaction
		qtx := s.q.WithTx(tx)

		// Try to create the file within the transaction
		dbFile, txErr := qtx.CreateFile(ctx, db.CreateFileParams{
			ID:        uuid.New().String(),
			SessionID: sessionID,
			Path:      path,
			Content:   content,
			Version:   version,
			MessageID: msgID,
			IsNew:     isNewInt,
		})
		if txErr != nil {
			// Rollback the transaction
			tx.Rollback()

			// Check if this is a uniqueness constraint violation
			if strings.Contains(txErr.Error(), "UNIQUE constraint failed") {
				if attempt < maxRetries-1 {
					// If we have retries left, increment version and try again
					version++
					continue
				}
			}
			return File{}, txErr
		}

		// Commit the transaction
		if txErr = tx.Commit(); txErr != nil {
			return File{}, fmt.Errorf("failed to commit transaction: %w", txErr)
		}

		file = s.fromDBItem(dbFile)
		s.Publish(pubsub.CreatedEvent, file)
		return file, nil
	}

	return file, err
}

func (s *service) Get(ctx context.Context, id string) (File, error) {
	dbFile, err := s.q.GetFile(ctx, id)
	if err != nil {
		return File{}, err
	}
	return s.fromDBItem(dbFile), nil
}

func (s *service) GetByPathAndSession(ctx context.Context, path, sessionID string) (File, error) {
	dbFile, err := s.q.GetFileByPathAndSession(ctx, db.GetFileByPathAndSessionParams{
		Path:      path,
		SessionID: sessionID,
	})
	if err != nil {
		return File{}, err
	}
	return s.fromDBItem(dbFile), nil
}

func (s *service) ListBySession(ctx context.Context, sessionID string) ([]File, error) {
	dbFiles, err := s.q.ListFilesBySession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	files := make([]File, len(dbFiles))
	for i, dbFile := range dbFiles {
		files[i] = s.fromDBItem(dbFile)
	}
	return files, nil
}

func (s *service) ListLatestSessionFiles(ctx context.Context, sessionID string) ([]File, error) {
	dbFiles, err := s.q.ListLatestSessionFiles(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	files := make([]File, len(dbFiles))
	for i, dbFile := range dbFiles {
		files[i] = s.fromDBItem(dbFile)
	}
	return files, nil
}

func (s *service) ListBySessionBeforeMessage(ctx context.Context, sessionID, beforeMessageID string) ([]File, error) {
	dbFiles, err := s.q.ListFilesBeforeMessage(ctx, db.ListFilesBeforeMessageParams{
		SessionID: sessionID,
		MessageID: beforeMessageID,
	})
	if err != nil {
		return nil, err
	}
	files := make([]File, len(dbFiles))
	for i, dbFile := range dbFiles {
		files[i] = s.fromDBItem(dbFile)
	}
	return files, nil
}

func (s *service) Delete(ctx context.Context, id string) error {
	file, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	err = s.q.DeleteFile(ctx, id)
	if err != nil {
		return err
	}
	s.Publish(pubsub.DeletedEvent, file)
	return nil
}

func (s *service) DeleteSessionFiles(ctx context.Context, sessionID string) error {
	files, err := s.ListBySession(ctx, sessionID)
	if err != nil {
		return err
	}
	for _, file := range files {
		err = s.Delete(ctx, file.ID)
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *service) DeleteSessionFilesFromMessage(ctx context.Context, sessionID, fromMessageID string) error {
	return s.q.DeleteSessionFilesByMessage(ctx, db.DeleteSessionFilesByMessageParams{
		SessionID: sessionID,
		MessageID: fromMessageID,
	})
}

func (s *service) DeleteSessionFilesCreatedAfter(ctx context.Context, sessionID string, cutoffTime int64) error {
	return s.q.DeleteSessionFilesCreatedAfter(ctx, db.DeleteSessionFilesCreatedAfterParams{
		SessionID: sessionID,
		CreatedAt: cutoffTime,
	})
}

func (s *service) DeleteFileVersionsByMessageID(ctx context.Context, sessionID, messageID string) error {
	return s.q.DeleteFileVersionsByMessageID(ctx, db.DeleteFileVersionsByMessageIDParams{
		SessionID: sessionID,
		MessageID: messageID,
	})
}

func (s *service) fromDBItem(item db.File) File {
	isNew := false
	if item.IsNew != 0 {
		isNew = true
	}
	messageID := ""
	if item.MessageID.Valid {
		messageID = item.MessageID.String
	}
	return File{
		ID:        item.ID,
		SessionID: item.SessionID,
		Path:      item.Path,
		Content:   item.Content,
		Version:   item.Version,
		MessageID: messageID,
		IsNew:     isNew,
		CreatedAt: item.CreatedAt,
		UpdatedAt: item.UpdatedAt,
	}
}