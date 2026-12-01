package server

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	json "github.com/openvaultdb/openvaultdb-go/internal/jsoncompat"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/dal-go/dalgo/dal"
	"github.com/openvaultdb/openvaultdb-go/pkg/core"
)

const (
	defaultSnapshotSlots = 2 // with defaultSnapshotBytes: at most 1 GiB globally
	defaultSnapshotBytes = 512 << 20
	defaultSnapshotRows  = 1_000_000
	maxPageBytes         = 7 << 20
	snapshotLifetime     = 5 * time.Minute
)

// SnapshotLimits bounds the disk spool behind paged TugQL queries. The most
// disk a server can use for snapshots is Slots * Bytes.
type SnapshotLimits struct {
	Slots int   // concurrent snapshots, including captures still being built
	Bytes int64 // spooled bytes of one snapshot
	Rows  int   // rows of one snapshot
}

// DefaultSnapshotLimits returns the limits a server uses without
// WithSnapshotLimits: 2 snapshots of at most 512 MiB and 1,000,000 rows.
func DefaultSnapshotLimits() SnapshotLimits {
	return SnapshotLimits{Slots: defaultSnapshotSlots, Bytes: defaultSnapshotBytes, Rows: defaultSnapshotRows}
}

// WithSnapshotLimits sets the snapshot spool limits. Every field must be
// positive: a zero or negative value never means "unlimited", and the option
// panics when the server is built, as WithAccessInstanceID does.
//
// An operator on a memory-backed file system, such as Cloud Run, where the
// spool in the temporary directory counts against the instance memory, should
// set Slots * Bytes well below the instance memory (for example 1 slot of
// 128 MiB on a 512 MiB instance), because a spool as large as the memory can
// crash the instance.
func WithSnapshotLimits(limits SnapshotLimits) Option {
	return func(s *Server) {
		if limits.Slots <= 0 || limits.Bytes <= 0 || limits.Rows <= 0 {
			panic(fmt.Sprintf("invalid WithSnapshotLimits: slots, bytes and rows must be positive, got %+v", limits))
		}
		s.snapshotLimits = limits
	}
}

// querySnapshot contains no live reader or transaction. Its complete result
// was captured into a private temporary file before the first page was sent.
type querySnapshot struct {
	rights    rightsCapture
	path      string
	bytes     int64
	db        *core.Database
	queryHash [32]byte
	actorHash [32]byte
	pageSize  int
	id        string
	expiresAt time.Time
	timer     *time.Timer
}

type snapshotTempFile interface {
	io.Writer
	io.Closer
	Name() string
}

var (
	readSnapshotRand       = rand.Read
	snapshotTimerAfterFunc = time.AfterFunc
	createSnapshotTemp     = func(dir string) (snapshotTempFile, error) { return os.CreateTemp(dir, "snapshot-*") }
	readSnapshotDir        = os.ReadDir
	seekSnapshotFile       = func(f *os.File, offset int64, whence int) (int64, error) { return f.Seek(offset, whence) }
	snapshotMkdirAll       = os.MkdirAll
	snapshotLstat          = os.Lstat
	removeSnapshotFile     = os.Remove
	marshalSnapshotRow     = json.Marshal
)

func newSnapshotIdentity() (string, error) {
	var id [32]byte
	if _, err := readSnapshotRand(id[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(id[:]), nil
}

// A signed offset makes every page token stable and retryable without keeping
// a token map proportional to the number of pages. The server key also lets
// a repeated close verify a token after the spool has been removed.
func (s *Server) pageToken(id string, offset int64, dbID string, queryHash, actorHash [32]byte, pageSize int) string {
	position := strconv.FormatInt(offset, 10)
	mac := hmac.New(sha256.New, s.snapshotKey[:])
	_, _ = mac.Write([]byte(id + "." + position + "." + dbID + "." + strconv.Itoa(pageSize)))
	_, _ = mac.Write(queryHash[:])
	_, _ = mac.Write(actorHash[:])
	return id + "." + position + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)[:16])
}

func (s *Server) pageOffset(token, dbID string, queryHash, actorHash [32]byte, pageSize int) (string, int64, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", 0, false
	}
	idBytes, decodeErr := base64.RawURLEncoding.DecodeString(parts[0])
	if decodeErr != nil || len(idBytes) != 32 {
		return "", 0, false
	}
	offset, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || offset < 0 || offset > s.snapshotLimits.Bytes {
		return "", 0, false
	}
	want := s.pageToken(parts[0], offset, dbID, queryHash, actorHash, pageSize)
	if subtle.ConstantTimeCompare([]byte(want), []byte(token)) != 1 {
		return "", 0, false
	}
	return parts[0], offset, true
}

func (s *Server) handlePagedTugQL(w http.ResponseWriter, r *http.Request, db *core.Database, query dal.StructuredQuery, doc []byte) {
	w.Header().Set("Cache-Control", "no-store")
	if refuseRetainedOperation(w, db) || !validPagingHeaders(w, r) {
		return
	}
	if db.HasAccessPolicies() {
		writeError(w, http.StatusUnprocessableEntity, "snapshot_unsupported", "consistent result paging is unavailable for policy-protected databases")
		return
	}
	pageSize, err := strconv.Atoi(r.Header.Get("OVDB-Page-Size"))
	if err != nil || pageSize < 1 || pageSize > 1000 {
		writeError(w, http.StatusBadRequest, "bad_request", "OVDB-Page-Size must be 1..1000")
		return
	}
	if query.Limit() != 0 || query.Offset() != 0 {
		writeError(w, http.StatusBadRequest, "invalid_tugql", "paged TugQL requires limit and offset to be zero")
		return
	}
	queryHash := sha256.Sum256(doc)
	actorHash := sha256.Sum256([]byte(r.Header.Get("Authorization")))
	closeHeader := r.Header.Get("OVDB-Page-Close")
	if closeHeader != "" && closeHeader != "true" {
		writeError(w, http.StatusBadRequest, "bad_request", "OVDB-Page-Close must be true")
		return
	}
	if closeHeader == "true" {
		token := r.Header.Get("OVDB-Page-Token")
		if token == "" {
			writeError(w, http.StatusBadRequest, "bad_request", "OVDB-Page-Token is required to close a snapshot")
			return
		}
		s.closeSnapshot(w, token, db, queryHash, actorHash, pageSize)
		return
	}
	if token := r.Header.Get("OVDB-Page-Token"); token != "" {
		s.serveSnapshotPage(w, token, db, queryHash, actorHash, pageSize)
		return
	}
	if !s.reserveSnapshotSlot() {
		writeError(w, http.StatusServiceUnavailable, "snapshot_capacity", "too many active query snapshots")
		return
	}
	reserved := true
	defer func() {
		if reserved {
			s.releaseSnapshotSlot()
		}
	}()
	if s.snapshotDirErr != nil {
		s.writeInternalError(w, r, "query snapshot storage is unavailable", s.snapshotDirErr)
		return
	}
	collections, err := core.QueryCollections(query)
	if err != nil {
		s.writeMappedError(w, r, err)
		return
	}
	targets := make([]relationalTarget, 0, len(collections))
	for _, collection := range collections {
		targets = append(targets, relationalTarget{database: db.ID(), collection: collection})
	}
	capture, err := serverCaptureRights(s, map[string]*core.Database{db.ID(): db}, targets)
	if err != nil {
		s.rightsError(w, err)
		return
	}
	limits := s.snapshotLimits
	limits.Bytes -= int64(capture.reservedBytes)
	if limits.Bytes <= 0 {
		s.rightsError(w, fmt.Errorf("snapshot metadata budget"))
		return
	}
	path, size, err := spoolTugQL(r.Context(), db, query, s.snapshotDir, limits, capture.reservedBytes)
	if err != nil {
		var bound *snapshotBoundError
		if errors.As(err, &bound) {
			writeError(w, http.StatusRequestEntityTooLarge, "snapshot_too_large", bound.Error())
		} else {
			s.writeMappedError(w, r, err)
		}
		return
	}
	id, err := newSnapshotIdentity()
	if err != nil {
		_ = os.Remove(path)
		s.writeInternalError(w, r, "failed to create query snapshot", err)
		return
	}
	snap := &querySnapshot{rights: capture, path: path, bytes: size, db: db, queryHash: queryHash,
		actorHash: actorHash, pageSize: pageSize, id: id, expiresAt: time.Now().Add(snapshotLifetime)}
	s.mu.RLock()
	if s.dbs[db.ID()] != db {
		s.mu.RUnlock()
		_ = os.Remove(path)
		writeError(w, http.StatusGone, "snapshot_expired", "database was unmounted during snapshot capture")
		return
	}
	s.snapshotMu.Lock()
	if s.snapshots == nil {
		s.snapshots = make(map[string]*querySnapshot)
	}
	s.snapshots[id] = snap
	snap.timer = snapshotTimerAfterFunc(snapshotLifetime, func() { s.expireSnapshot(snap) })
	s.snapshotMu.Unlock()
	s.mu.RUnlock()
	reserved = false
	s.serveSnapshotPage(w, s.pageToken(id, 0, db.ID(), queryHash, actorHash, pageSize), db, queryHash, actorHash, pageSize)
}

type snapshotBoundError string

func (e *snapshotBoundError) Error() string { return string(*e) }

func spoolTugQL(ctx context.Context, db *core.Database, query dal.StructuredQuery, dir string, limits SnapshotLimits, metadataBytes int) (path string, size int64, err error) {
	if db.NoRetention() {
		return "", 0, errRetentionNotAuthorized
	}
	f, err := createSnapshotTemp(dir)
	if err != nil {
		return "", 0, err
	}
	defer func() {
		if closeErr := f.Close(); err == nil && closeErr != nil {
			err = closeErr
		}
		if err != nil {
			_ = os.Remove(f.Name())
		}
	}()
	w := bufio.NewWriterSize(f, 64<<10)
	rows := 0
	err = db.StreamTugQLSnapshot(ctx, query, func(rec core.Record) error {
		row, marshalErr := marshalSnapshotRow(struct {
			Key  string         `json:"key"`
			Data map[string]any `json:"data,omitempty"`
		}{Key: rec.Key.String(), Data: rec.Data})
		if marshalErr != nil {
			return marshalErr
		}
		rowBudget := maxPageBytes
		if metadataBytes > 0 {
			rowBudget -= metadataBytes + 2048
		}
		if len(row) > rowBudget {
			bound := snapshotBoundError("one query row exceeds the page size limit")
			return &bound
		}
		if rows >= limits.Rows || size+int64(len(row))+1 > limits.Bytes {
			bound := snapshotBoundError("query snapshot exceeds its row or disk size limit")
			return &bound
		}
		if _, writeErr := w.Write(row); writeErr != nil {
			return writeErr
		}
		if writeErr := w.WriteByte('\n'); writeErr != nil {
			return writeErr
		}
		size += int64(len(row)) + 1
		rows++
		return nil
	})
	if err != nil {
		return "", 0, err
	}
	if err = w.Flush(); err != nil {
		return "", 0, err
	}
	return f.Name(), size, nil
}

// prepareSnapshotDir uses a private stable directory so a new server can reap
// files left by a crash. Active captures last at most one minute and live
// snapshots at most five; the extra minute avoids touching an active file.
func prepareSnapshotDir() (string, error) {
	dir := filepath.Join(os.TempDir(), "ovdb-query-snapshots-"+strconv.Itoa(os.Getuid()))
	if err := snapshotMkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	info, err := snapshotLstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		return "", fmt.Errorf("query snapshot directory is not private")
	}
	entries, err := readSnapshotDir(dir)
	if err != nil {
		return "", err
	}
	cutoff := time.Now().Add(-snapshotLifetime - time.Minute)
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "snapshot-") || !entry.Type().IsRegular() {
			continue
		}
		fileInfo, statErr := entry.Info()
		if statErr == nil && fileInfo.ModTime().Before(cutoff) {
			_ = os.Remove(filepath.Join(dir, entry.Name()))
		}
	}
	return dir, nil
}

// CloseSnapshots removes all materialized query results. Call after stopping
// HTTP serving and draining in-flight requests during shutdown.
func (s *Server) CloseSnapshots() {
	s.snapshotMu.Lock()
	defer s.snapshotMu.Unlock()
	for _, snap := range s.snapshots {
		s.removeSnapshotLocked(snap)
	}
}

func (s *Server) expireSnapshotsForDB(db *core.Database) {
	s.snapshotMu.Lock()
	defer s.snapshotMu.Unlock()
	for _, snap := range s.snapshots {
		if snap.db == db {
			s.removeSnapshotLocked(snap)
		}
	}
}

func (s *Server) reserveSnapshotSlot() bool {
	s.snapshotMu.Lock()
	defer s.snapshotMu.Unlock()
	if s.snapshotSlots >= s.snapshotLimits.Slots {
		return false
	}
	s.snapshotSlots++
	return true
}

func (s *Server) releaseSnapshotSlot() {
	s.snapshotMu.Lock()
	s.snapshotSlots--
	s.snapshotMu.Unlock()
}

func (s *Server) expireSnapshot(snap *querySnapshot) {
	s.snapshotMu.Lock()
	defer s.snapshotMu.Unlock()
	if s.snapshots[snap.id] == snap {
		s.removeSnapshotLocked(snap)
	}
}

// closeSnapshot releases the file and capacity slot immediately. A valid
// signed token remains a successful no-op after release, so clients can retry
// a close whose 204 response was lost.
func (s *Server) closeSnapshot(w http.ResponseWriter, token string, db *core.Database, queryHash, actorHash [32]byte, pageSize int) {
	if refuseRetainedOperation(w, db) {
		return
	}
	id, _, valid := s.pageOffset(token, db.ID(), queryHash, actorHash, pageSize)
	if !valid {
		writeError(w, http.StatusBadRequest, "invalid_page_token", "query page token is invalid")
		return
	}
	s.snapshotMu.Lock()
	if snap := s.snapshots[id]; snap != nil {
		if snap.db != db || snap.queryHash != queryHash || snap.actorHash != actorHash || snap.pageSize != pageSize {
			s.snapshotMu.Unlock()
			writeError(w, http.StatusForbidden, "forbidden", "query snapshot belongs to another database or credential")
			return
		}
		s.removeSnapshotLocked(snap)
	}
	s.snapshotMu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

// A token identifies a fixed byte offset in the immutable spool, so retries
// return the same page. Hold snapshotMu only for lookup and bounded disk read;
// release it before the network write.
func (s *Server) serveSnapshotPage(w http.ResponseWriter, token string, db *core.Database, queryHash, actorHash [32]byte, pageSize int) {
	if refuseRetainedOperation(w, db) {
		return
	}
	parts := strings.Split(token, ".")
	s.snapshotMu.Lock()
	var snap *querySnapshot
	if len(parts) == 3 {
		snap = s.snapshots[parts[0]]
	}
	if snap == nil || time.Now().After(snap.expiresAt) {
		if snap != nil {
			s.removeSnapshotLocked(snap)
		}
		s.snapshotMu.Unlock()
		writeError(w, http.StatusGone, "snapshot_expired", "query snapshot expired; restart the query")
		return
	}
	if snap.db != db || snap.actorHash != actorHash {
		s.snapshotMu.Unlock()
		writeError(w, http.StatusForbidden, "forbidden", "query snapshot belongs to another database or credential")
		return
	}
	if snap.queryHash != queryHash || snap.pageSize != pageSize {
		s.snapshotMu.Unlock()
		writeError(w, http.StatusBadRequest, "bad_request", "query or page size does not match the snapshot")
		return
	}
	_, offset, valid := s.pageOffset(token, db.ID(), queryHash, actorHash, pageSize)
	if !valid || offset > snap.bytes {
		s.snapshotMu.Unlock()
		writeError(w, http.StatusGone, "snapshot_expired", "query page token is invalid; restart the query")
		return
	}
	f, err := os.Open(snap.path)
	if err != nil {
		s.removeSnapshotLocked(snap)
		s.snapshotMu.Unlock()
		writeError(w, http.StatusGone, "snapshot_expired", "query snapshot is unavailable; restart the query")
		return
	}
	if _, err = seekSnapshotFile(f, offset, io.SeekStart); err != nil {
		_ = f.Close()
		s.removeSnapshotLocked(snap)
		s.snapshotMu.Unlock()
		writeError(w, http.StatusGone, "snapshot_expired", "query snapshot is unavailable; restart the query")
		return
	}
	reader := bufio.NewReader(f)
	rows := make([]json.RawMessage, 0, pageSize)
	pageBytes := snap.rights.reservedBytes
	if pageBytes > 0 {
		pageBytes += 2048
	}
	for len(rows) < pageSize && offset < snap.bytes {
		row, readErr := reader.ReadBytes('\n')
		if readErr != nil {
			_ = f.Close()
			s.removeSnapshotLocked(snap)
			s.snapshotMu.Unlock()
			writeError(w, http.StatusGone, "snapshot_expired", "query snapshot is damaged; restart the query")
			return
		}
		if pageBytes+len(row) > maxPageBytes {
			if len(rows) > 0 {
				break
			}
			_ = f.Close()
			s.removeSnapshotLocked(snap)
			s.snapshotMu.Unlock()
			s.writeMappedError(w, nil, core.ErrResultTooLarge)
			return
		}
		rows = append(rows, json.RawMessage(row[:len(row)-1]))
		pageBytes += len(row)
		offset += int64(len(row))
	}
	_ = f.Close()
	response := map[string]any{
		"records":           rows,
		"snapshotToken":     s.pageToken(snap.id, 0, db.ID(), queryHash, actorHash, pageSize),
		"snapshotExpiresAt": snap.expiresAt.UTC().Format(time.RFC3339),
	}
	if offset < snap.bytes {
		response["nextPageToken"] = s.pageToken(snap.id, offset, db.ID(), queryHash, actorHash, pageSize)
	}
	attachRights(response, snap.rights.rights, snap.rights.allUsed())
	s.snapshotMu.Unlock()
	s.writeRightsResult(w, nil, response, snap.rights, snap.rights.allUsed(), maxPageBytes)
}

func (s *Server) removeSnapshotLocked(snap *querySnapshot) {
	delete(s.snapshots, snap.id)
	if snap.timer != nil {
		snap.timer.Stop()
	}
	s.snapshotSlots--
	if err := removeSnapshotFile(snap.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		s.logger.Warn("failed to remove query snapshot", "error", fmt.Errorf("remove temporary file: %w", err))
	}
}
