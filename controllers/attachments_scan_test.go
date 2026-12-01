package controllers

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"stonesuite-backend/malware"
	"stonesuite-backend/storage"
)

const scanPrefix = "acme/lead/rec-1/"

type memStore struct {
	objects map[string][]byte
	putErr  error
}

func (m *memStore) GetLimited(_ context.Context, key string, _ int64) ([]byte, error) {
	b, ok := m.objects[key]
	if !ok {
		return nil, storage.ErrNotFound
	}
	return b, nil
}

func (m *memStore) Put(_ context.Context, key, _ string, body []byte) error {
	if m.putErr != nil {
		return m.putErr
	}
	m.objects[key] = body
	return nil
}

func (m *memStore) Delete(_ context.Context, key string) error {
	delete(m.objects, key)
	return nil
}

// contentScanner flags a body of "virus" and fails on "broken".
type contentScanner struct{}

func (contentScanner) Scan(_ context.Context, r io.Reader) (malware.Result, error) {
	b, err := io.ReadAll(r)
	if err != nil {
		return malware.Result{}, err
	}
	switch string(b) {
	case "virus":
		return malware.Result{Infected: true, Signature: "Test-Signature"}, nil
	case "broken":
		return malware.Result{}, errors.New("clamd down")
	}
	return malware.Result{}, nil
}

func newMemStore(bodies ...string) (*memStore, []string, []string) {
	m := &memStore{objects: map[string][]byte{}}
	var keys, types []string
	for i, b := range bodies {
		key := scanPrefix + string(rune('a'+i)) + ".pdf"
		m.objects[key] = []byte(b)
		keys = append(keys, key)
		types = append(types, "application/pdf")
	}
	return m, keys, types
}

func TestSealScanned_CleanFilesMoveToNewKeys(t *testing.T) {
	store, keys, types := newMemStore("one", "three")
	sealed, err := sealScanned(context.Background(), store, contentScanner{}, scanPrefix, keys, types)
	require.NoError(t, err)
	require.Len(t, sealed, 2)
	for i, s := range sealed {
		assert.NotEqual(t, keys[i], s.key)
		assert.True(t, attachmentKeyForRecord(s.key, scanPrefix), s.key)
		assert.True(t, storedKeyOwnedByRecord(s.key, "acme", "rec-1"), s.key)
		assert.Equal(t, store.objects[keys[i]], store.objects[s.key])
		assert.Equal(t, int64(len(store.objects[s.key])), s.size)
	}
}

func TestSealScanned_Failures(t *testing.T) {
	tests := []struct {
		name         string
		second       string
		wantErr      error
		wantInfected bool
		// wantLeft is how many objects remain: originals only, never a copy.
		wantLeft int
	}{
		{"infected upload is deleted", "virus", nil, true, 1},
		{"scanner down keeps originals", "broken", errScanUnavailable, false, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store, keys, types := newMemStore("fine", tt.second)
			sealed, err := sealScanned(context.Background(), store, contentScanner{}, scanPrefix, keys, types)
			assert.Nil(t, sealed)
			var infected *infectedError
			assert.Equal(t, tt.wantInfected, errors.As(err, &infected))
			if tt.wantErr != nil {
				assert.ErrorIs(t, err, tt.wantErr)
			}
			assert.Len(t, store.objects, tt.wantLeft)
			for key := range store.objects {
				assert.False(t, strings.Contains(key, sealedKeyPrefix), "copy left behind: %s", key)
			}
		})
	}
}

func TestSealScanned_MissingAndUnstorable(t *testing.T) {
	store, keys, types := newMemStore("fine")
	_, err := sealScanned(context.Background(), store, contentScanner{}, scanPrefix, []string{scanPrefix + "gone.pdf"}, types)
	require.ErrorIs(t, err, errAttachmentNotUploaded)

	store.putErr = errors.New("r2 down")
	_, err = sealScanned(context.Background(), store, contentScanner{}, scanPrefix, keys, types)
	require.ErrorIs(t, err, errScanUnavailable)
}

func TestFailScan_Statuses(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want int
	}{
		{"infected", &infectedError{index: 0, signature: "S"}, http.StatusBadRequest},
		{"not uploaded", errAttachmentNotUploaded, http.StatusConflict},
		{"unavailable", errScanUnavailable, http.StatusServiceUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			failScan(rec, httptest.NewRequest(http.MethodPost, "/", nil), "ident-1", "rec-1", tt.err)
			assert.Equal(t, tt.want, rec.Code)
			assert.NotContains(t, rec.Body.String(), "clamd")
		})
	}
}
