package controllers

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"stonesuite-backend/malware"
	"stonesuite-backend/storage"
)

const (
	// sealedKeyPrefix starts the file segment of a scanned copy.
	sealedKeyPrefix = "scanned-"
	// sealedKeyIDBytes is the random part that makes a sealed key unguessable.
	sealedKeyIDBytes = 12
	// attachmentStatusClean is the only status whose file may be downloaded.
	attachmentStatusClean = "clean"
)

// fileScanner is the malware scanner confirm needs (*malware.Client).
type fileScanner interface {
	Scan(ctx context.Context, r io.Reader) (malware.Result, error)
}

// scanStore is the subset of *storage.Client sealing a scanned file needs.
type scanStore interface {
	GetLimited(ctx context.Context, key string, maxBytes int64) ([]byte, error)
	Put(ctx context.Context, key, contentType string, body []byte) error
	Delete(ctx context.Context, key string) error
}

// errScanUnavailable marks a file that could not be scanned or stored.
var errScanUnavailable = errors.New("attachment could not be scanned")

// infectedError names the file of a batch that the scanner rejected.
type infectedError struct {
	index     int
	signature string
}

// Error implements error.
func (e *infectedError) Error() string {
	return fmt.Sprintf("attachment %d is infected: %s", e.index+1, e.signature)
}

// sealedFile is the scanned copy of one upload.
type sealedFile struct {
	key  string
	size int64
}

// WithScanner makes confirm scan every file before saving it. A nil scanner
// leaves scanning off.
func (h *AttachmentOps) WithScanner(s fileScanner) *AttachmentOps {
	h.scanner = s
	return h
}

// sealScanned scans each uploaded object and writes the bytes that were scanned
// to a new key under prefix. The new key matters: the browser's upload URL stays
// valid for a few minutes, so the original object could be overwritten after the
// scan. An infected upload is deleted. On any error no copy is left behind and
// the other originals are kept, so confirm can be retried.
func sealScanned(
	ctx context.Context, store scanStore, scanner fileScanner,
	prefix string, keys, contentTypes []string,
) ([]sealedFile, error) {
	sealed := make([]sealedFile, 0, len(keys))
	fail := func(err error) ([]sealedFile, error) {
		for _, s := range sealed {
			deleteObject(ctx, store, s.key)
		}
		return nil, err
	}
	for i, key := range keys {
		body, err := store.GetLimited(ctx, key, maxFileSizeBytes)
		if errors.Is(err, storage.ErrNotFound) {
			return fail(fmt.Errorf("attachment %d: %w", i+1, errAttachmentNotUploaded))
		}
		if err != nil {
			return fail(fmt.Errorf("attachment %d: read object: %w: %w", i+1, errScanUnavailable, err))
		}
		res, err := scanner.Scan(ctx, bytes.NewReader(body))
		if err != nil {
			return fail(fmt.Errorf("attachment %d: %w: %w", i+1, errScanUnavailable, err))
		}
		if res.Infected {
			deleteObject(ctx, store, key)
			return fail(&infectedError{index: i, signature: res.Signature})
		}
		newKey, err := sealedKey(prefix, key)
		if err != nil {
			return fail(fmt.Errorf("attachment %d: %w: %w", i+1, errScanUnavailable, err))
		}
		if err := store.Put(ctx, newKey, contentTypes[i], body); err != nil {
			return fail(fmt.Errorf("attachment %d: store scanned copy: %w: %w", i+1, errScanUnavailable, err))
		}
		sealed = append(sealed, sealedFile{key: newKey, size: int64(len(body))})
	}
	return sealed, nil
}

// sealedKey builds the key of a scanned copy: the record prefix, a random
// marker and the uploaded file segment.
func sealedKey(prefix, uploadedKey string) (string, error) {
	id := make([]byte, sealedKeyIDBytes)
	if _, err := rand.Read(id); err != nil {
		return "", fmt.Errorf("random key: %w", err)
	}
	return prefix + sealedKeyPrefix + hex.EncodeToString(id) + "-" + strings.TrimPrefix(uploadedKey, prefix), nil
}

// deleteObject removes an object best-effort; a failure only leaves an orphan.
func deleteObject(ctx context.Context, store scanStore, key string) {
	// The request may already be cancelled, and cleanup must still run.
	if err := store.Delete(context.WithoutCancel(ctx), key); err != nil {
		slog.Warn("attachment scan: delete object failed", "key", key, "error", err)
	}
}

// failScan maps a sealScanned error to a response and logs it.
func failScan(w http.ResponseWriter, r *http.Request, identityID, recordID string, err error) {
	var infected *infectedError
	if errors.As(err, &infected) {
		logSecurityEvent(r, "attachment_infected",
			"identity", identityID, "record", recordID, "signature", infected.signature)
		fail(w, http.StatusBadRequest, fmt.Sprintf(
			"Attachment %d was rejected because it contains malware.", infected.index+1))
		return
	}
	if errors.Is(err, errAttachmentNotUploaded) {
		failObjectVerify(w, err)
		return
	}
	slog.Error("attachment scan failed", "record", recordID, "error", err)
	fail(w, http.StatusServiceUnavailable, "Files could not be scanned for malware. Please try again.")
}
