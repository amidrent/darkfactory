package bridge

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"

	"df3/internal/book"
	"df3/internal/fault"
	"df3/internal/tracking"
	"golang.org/x/sys/unix"
)

// One immutable v1 host grant per bridge. Only the intersection of the private
// grant and the controller's fleet is eligible for admission to the live Book.
type trackGrant struct {
	reporter *tracking.Reporter
	projects map[string]bool
	writer   chan struct{}
}

// EnableTracking must be called before serving. LoadReporter owns the private
// file and v1 credential rules; no operator credential is a reporter fallback.
func (s *Server) EnableTracking(keyFile string, fleet []string) error {
	invalid := fault.New("BRIDGE_TRACK", "Use a separate private reporter grant and an enrolled fleet with --write")
	if !s.Write || !tokenRe.MatchString(s.Token) || s.track != nil {
		return invalid
	}
	fd, err := unix.Openat2(unix.AT_FDCWD, keyFile, &unix.OpenHow{
		Flags: unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NONBLOCK, Resolve: unix.RESOLVE_NO_SYMLINKS,
	})
	if err != nil {
		return invalid
	}
	f := os.NewFile(uintptr(fd), keyFile)
	defer f.Close()
	reporter := loadTrackReporter(f, s.Token)
	if reporter == nil {
		return invalid
	}
	projects := make(map[string]bool, len(fleet))
	overlap := false
	for _, id := range fleet {
		if _, seen := projects[id]; seen || !projectIDRe.MatchString(id) {
			return invalid
		}
		projects[id] = reporter.Allows(id)
		overlap = overlap || projects[id]
	}
	if !overlap {
		return invalid
	}
	s.track = &trackGrant{reporter: reporter, projects: projects, writer: make(chan struct{}, 1)}
	return nil
}

// Reporter exposes transport authorization but not its two host secrets.
// Pin the private file across LoadReporter and the additional operator-key
// separation check. Refuse concurrent rotation; never keep a second key copy.
func loadTrackReporter(f *os.File, operator string) *tracking.Reporter {
	var st unix.Stat_t
	if unix.Fstat(int(f.Fd()), &st) != nil || st.Mode != unix.S_IFREG|0600 || st.Nlink != 1 || st.Uid != uint32(os.Geteuid()) || st.Size < 1 || st.Size > tracking.MaxInput {
		return nil
	}
	reporter, err := tracking.LoadReporter(f.Name())
	if err != nil || reporter.Authorize(operator) {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(f, tracking.MaxInput+1))
	var after unix.Stat_t
	if err != nil || int64(len(raw)) != st.Size || unix.Lstat(f.Name(), &after) != nil ||
		after.Dev != st.Dev || after.Ino != st.Ino || after.Ctim != st.Ctim {
		return nil
	}
	var keys struct {
		Transport string `json:"bearer"`
		Signing   string `json:"signing_key"`
		Usage     string `json:"usage_key"`
	}
	if json.Unmarshal(raw, &keys) != nil || !reporter.Authorize(keys.Transport) ||
		subtle.ConstantTimeCompare([]byte(operator), []byte(keys.Signing)) == 1 || subtle.ConstantTimeCompare([]byte(operator), []byte(keys.Usage)) == 1 {
		return nil
	}
	return reporter
}

func (s Server) handleTrack(w http.ResponseWriter, r *http.Request) {
	if ValidateAddr(r.Host) != nil || r.Method != http.MethodPost {
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	token := bearer(r)
	if token == "" || subtle.ConstantTimeCompare([]byte(token), []byte(s.Token)) == 1 {
		unauthorized(w)
		return
	}
	// Withdrawal is an outage, not a permanent rejection of spooled work.
	if s.track == nil {
		writeError(w, http.StatusServiceUnavailable, "track_unavailable")
		return
	}
	if !s.track.reporter.Authorize(token) {
		unauthorized(w)
		return
	}
	if !s.Write || s.ReadOnlyPath != "" {
		writeError(w, http.StatusForbidden, "read_only")
		return
	}
	if s.Book == nil {
		writeError(w, http.StatusServiceUnavailable, "book_unavailable")
		return
	}
	raw, fields, status, _ := readStrictJSON(w, r, tracking.MaxInput)
	if status != 0 || r.URL.ForceQuery || len(r.Header.Values("Content-Encoding")) != 0 {
		writeError(w, http.StatusBadRequest, book.ErrTrackInvalid.Error())
		return
	}
	record, err := s.track.reporter.Verify(raw)
	if err != nil {
		// Verify intentionally collapses invalid signatures, measurements and
		// schema errors. A declared out-of-scope project is a grant denial.
		var scope struct {
			Project string `json:"project"`
		}
		if json.Unmarshal(fields["record"], &scope) == nil && projectIDRe.MatchString(scope.Project) && !s.track.projects[scope.Project] {
			writeError(w, http.StatusForbidden, "forbidden")
			return
		}
		writeError(w, http.StatusBadRequest, book.ErrTrackInvalid.Error())
		return
	}
	if !s.track.projects[record.Project()] {
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	ack, err := s.commitTrack(r.Context(), record)
	switch {
	case errors.Is(err, book.ErrTrackOrder):
		writeError(w, http.StatusConflict, book.ErrTrackOrder.Error())
	case errors.Is(err, book.ErrTrackConflict):
		writeError(w, http.StatusConflict, book.ErrTrackConflict.Error())
	case errors.Is(err, book.ErrTrackInvalid):
		writeError(w, http.StatusBadRequest, book.ErrTrackInvalid.Error())
	case errors.Is(err, errUnknownProject):
		writeError(w, http.StatusForbidden, "forbidden")
	case err != nil:
		writeError(w, http.StatusServiceUnavailable, "book_unavailable")
	case ack.Duplicate:
		writeJSON(w, http.StatusOK, ack)
	default:
		writeJSON(w, http.StatusCreated, ack)
	}
}

// Change has no context parameter. Bound the HTTP wait and allow at most one
// blocked writer per grant. Recheck cancellation and the maintenance fence
// inside the writer lock; a lost post-commit ack is safe to replay.
func (s Server) commitTrack(parent context.Context, record tracking.Record) (tracking.Ack, error) {
	ctx, cancel := context.WithTimeout(parent, tracking.Timeout)
	defer cancel()
	select {
	case s.track.writer <- struct{}{}:
	case <-ctx.Done():
		return tracking.Ack{}, ctx.Err()
	}
	type result struct {
		ack tracking.Ack
		err error
	}
	done := make(chan result, 1)
	go func() {
		defer func() { <-s.track.writer }()
		var ack tracking.Ack
		err := s.Book.Change(0, "track_"+record.Phase(), func(tx *book.Tx) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			// The Book handle pins the generation. Check its freeze barrier on
			// the verified predecessor without replaying the notification log.
			var window book.EventWindow
			for id := range tx.MigrationReceipts {
				window.Generation = id
			}
			if err := window.CheckState(tx.State); err != nil {
				return err
			}
			if tx.Projects[record.Project()].ID != record.Project() {
				return errUnknownProject
			}
			var applyErr error
			ack, applyErr = record.Apply(tx)
			return applyErr
		})
		done <- result{ack, err}
	}()
	select {
	case <-ctx.Done():
		return tracking.Ack{}, ctx.Err()
	case v := <-done:
		return v.ack, v.err
	}
}
