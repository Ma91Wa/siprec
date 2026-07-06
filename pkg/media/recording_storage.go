package media

import (
	"encoding/json"
	"os"
	"time"

	"github.com/sirupsen/logrus"

	"siprec-server/pkg/backup"
	"siprec-server/pkg/security/audit"
	"siprec-server/pkg/siprec"
	"siprec-server/pkg/telemetry/tracing"
)

// RecordingStorage defines how completed recordings are persisted
// after local capture.
type RecordingStorage interface {
	Upload(callUUID string, session *siprec.RecordingSession, localPath string) error
	Delete(callUUID string, session *siprec.RecordingSession, localPath string) error
	KeepLocalCopy() bool
}

// noopRecordingStorage is used when remote storage is disabled.
type noopRecordingStorage struct{}

func (noopRecordingStorage) Upload(string, *siprec.RecordingSession, string) error { return nil }
func (noopRecordingStorage) KeepLocalCopy() bool                                   { return true }
func (noopRecordingStorage) Delete(string, *siprec.RecordingSession, string) error { return nil }

// backupRecordingStorage uploads recordings using the backup storage utilities.
type backupRecordingStorage struct {
	logger        *logrus.Logger
	storage       backup.BackupStorage
	keepLocal     bool
	dateHierarchy bool
}

// NewRecordingStorage wraps a backup storage backend for recordings.
// When dateHierarchy is true, recordings are stored under a UTC YYYY/MM/DD path
// derived from the recording session start time.
func NewRecordingStorage(logger *logrus.Logger, store backup.BackupStorage, keepLocal, dateHierarchy bool) RecordingStorage {
	if store == nil {
		return noopRecordingStorage{}
	}
	return &backupRecordingStorage{
		logger:        logger,
		storage:       store,
		keepLocal:     keepLocal,
		dateHierarchy: dateHierarchy,
	}
}

func (b *backupRecordingStorage) Upload(callUUID string, session *siprec.RecordingSession, localPath string) error {
	if session == nil {
		return nil
	}

	backupID := session.ID
	if backupID == "" {
		backupID = callUUID
	}
	backupID = backupID + "-" + time.Now().Format("20060102-150405")

	// Optional date hierarchy (UTC) derived from the recording session start.
	keyPrefix := ""
	if b.dateHierarchy {
		start := session.StartTime
		if start.IsZero() {
			start = time.Now()
		}
		keyPrefix = start.UTC().Format("2006/01/02")
	}

	locations, err := b.storage.Upload(localPath, backupID, keyPrefix)
	if err != nil {
		audit.Log(tracing.ContextForCall(callUUID), b.logger, &audit.Event{
			Category:  "storage",
			Action:    "upload",
			Outcome:   audit.OutcomeFailure,
			CallID:    callUUID,
			SessionID: session.ID,
			Details: map[string]interface{}{
				"error": err.Error(),
			},
		})
		return err
	}

	b.logger.WithFields(logrus.Fields{
		"session_id": session.ID,
		"call_uuid":  callUUID,
		"stored_at":  locations,
	}).Info("Recording persisted to external storage")

	if err := saveRemoteRecordingLocations(localPath, locations); err != nil {
		b.logger.WithError(err).WithField("path", localPath).Warn("Failed to persist remote recording locations")
	}

	audit.Log(tracing.ContextForCall(callUUID), b.logger, &audit.Event{
		Category:  "storage",
		Action:    "upload",
		Outcome:   audit.OutcomeSuccess,
		CallID:    callUUID,
		SessionID: session.ID,
		Details: map[string]interface{}{
			"locations": locations,
		},
	})

	return nil
}

func (b *backupRecordingStorage) KeepLocalCopy() bool {
	return b.keepLocal
}

func (b *backupRecordingStorage) Delete(callUUID string, session *siprec.RecordingSession, localPath string) error {
	locations, err := loadRemoteRecordingLocations(localPath)
	if err != nil {
		b.logger.WithError(err).WithField("path", localPath).Warn("Failed to load remote recording locations for deletion")
	}

	var deleteErr error
	for _, location := range locations {
		if err := b.storage.Delete(location); err != nil {
			deleteErr = err
			b.logger.WithError(err).WithFields(logrus.Fields{
				"call_uuid": callUUID,
				"location":  location,
			}).Warn("Failed to delete recording from storage backend")
		}
	}

	if err := removeRemoteRecordingLocations(localPath); err != nil {
		b.logger.WithError(err).WithField("path", localPath).Debug("Failed to remove remote recording location metadata")
	}

	return deleteErr
}

// RemoveLocalRecording removes the local recording file when retention is
// disabled, along with its ".locations" sidecar (if any) so orphaned metadata
// files do not accumulate.
func RemoveLocalRecording(logger *logrus.Logger, path string) {
	if path == "" {
		return
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		logger.WithError(err).WithField("path", path).Warn("Failed to remove local recording after upload")
	}
	if err := os.Remove(locationMetadataPath(path)); err != nil && !os.IsNotExist(err) {
		logger.WithError(err).WithField("path", path).Debug("Failed to remove recording locations sidecar")
	}
}

func locationMetadataPath(localPath string) string {
	return localPath + ".locations"
}

func saveRemoteRecordingLocations(localPath string, locations []string) error {
	if len(locations) == 0 || localPath == "" {
		return nil
	}

	data, err := json.MarshalIndent(locations, "", "  ")
	if err != nil {
		return err
	}

	return os.WriteFile(locationMetadataPath(localPath), data, 0o600)
}

func loadRemoteRecordingLocations(localPath string) ([]string, error) {
	if localPath == "" {
		return nil, nil
	}

	data, err := os.ReadFile(locationMetadataPath(localPath))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	var locations []string
	if err := json.Unmarshal(data, &locations); err != nil {
		return nil, err
	}
	return locations, nil
}

func removeRemoteRecordingLocations(localPath string) error {
	if localPath == "" {
		return nil
	}
	if err := os.Remove(locationMetadataPath(localPath)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
