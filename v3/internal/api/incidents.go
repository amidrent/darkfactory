package api

import (
	"crypto/hmac"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"regexp"
	"strings"

	"df3/internal/book"
	"df3/internal/strict"
)

// OwnerIncident is a detached allowlist. Never serialize the underlying
// signals, reporter identity, grant, registry keys or track measurements.
type OwnerIncident struct {
	ID       string `json:"id"`
	Project  string `json:"project"`
	TrackID  string `json:"track_id"`
	Attempts int    `json:"attempts"`
	AtMS     int64  `json:"at_ms"`
}

var incidentID = regexp.MustCompile(`^[0-9a-f]{32}$`)
var incidentProject = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

func openIncident(s book.State, id string, at int64) (OwnerIncident, bool) {
	key := "circuit:" + id
	sig := s.Signals[key]
	if !incidentID.MatchString(id) || sig.ID != key || sig.Kind != "circuit" || sig.At <= 0 || sig.At > at || !incidentID.MatchString(sig.Ref) {
		return OwnerIncident{}, false
	}
	if ack, exists := s.Signals["circuit_ack:"+id]; exists && ack.At <= at {
		return OwnerIncident{}, false
	}
	run := s.TrackRuns[sig.Ref]
	if run.ID != sig.Ref || run.Status != book.TrackStatusInfraFailed || !incidentProject.MatchString(run.Project) || s.Projects[run.Project].ID != run.Project {
		return OwnerIncident{}, false
	}
	return OwnerIncident{ID: id, Project: run.Project, TrackID: run.ID, Attempts: 3, AtMS: sig.At}, true
}

// OwnerIncidents projects the same cut as Project, before it discards all
// operational signals. M1-45 wires the projection and ack into the split
// authenticated server profiles. There is no mini or demo representation.
func OwnerIncidents(s book.State, at int64, demoMode, mini bool) map[string]OwnerIncident {
	if demoMode || mini {
		return nil
	}
	out := make(map[string]OwnerIncident)
	for key := range s.Signals {
		if id, ok := strings.CutPrefix(key, "circuit:"); ok {
			if incident, open := openIncident(s, id, at); open {
				out[id] = incident
			}
		}
	}
	return out
}

// ServeIncidents is the loopback owner-only handler. It deliberately does
// not trust public Host/identity headers or fall back to the demo Book.
func (s Server) ServeIncidents(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
	h.Set("Referrer-Policy", "no-referrer")
	deny := func() { w.WriteHeader(http.StatusForbidden) }
	addr, err := netip.ParseAddrPort(s.Host)
	write := r.Method == http.MethodPost && r.URL.Path == "/api/incidents/ack"
	read := r.Method == http.MethodGet && r.URL.Path == "/api/incidents"
	if !read && !write || s.MiniOnly || err != nil || !addr.Addr().IsLoopback() || addr.Port() == 0 || r.Host != s.Host ||
		r.URL.IsAbs() || r.URL.RawPath != "" || r.URL.RawQuery != "" || r.URL.ForceQuery || r.RequestURI != r.URL.Path ||
		len(s.Secret) < 32 || len(r.Header.Values("Authorization")) != 1 || len(r.Header.Values("Tailscale-User-Login")) != 0 ||
		!hmac.Equal([]byte(r.Header.Get("Authorization")), []byte("Bearer "+s.Secret)) {
		deny()
		return
	}
	for name, value := range map[string]string{"Origin": "http://" + s.Host, "Sec-Fetch-Site": "same-origin"} {
		if vs := r.Header.Values(name); (write || len(vs) != 0) && (len(vs) != 1 || vs[0] != value) {
			deny()
			return
		}
	}
	if write && (!s.Write || len(r.Header.Values("Content-Type")) != 1 || r.Header.Get("Content-Type") != "application/json" || len(r.Header.Values("Content-Encoding")) != 0) {
		deny()
		return
	}
	if s.Live == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if read {
		state, err := s.Live.View(0)
		if err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		h.Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(struct{ Incidents map[string]OwnerIncident }{OwnerIncidents(state, state.Last, false, false)})
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 65536))
	if err != nil {
		deny()
		return
	}
	s.ackIncident(w, r, raw)
}

// Call only after the profile's owner, Origin, method and write gates. Both
// liveness and the expected timestamp are checked under the Book writer lock.
func (s Server) ackIncident(w http.ResponseWriter, r *http.Request, raw []byte) {
	var in struct {
		ID       string `json:"id"`
		Expected int64  `json:"expected_at_ms"`
	}
	fields, ok := strict.Object(raw)
	if !ok || !strictObjectFields(fields, []string{"id", "expected_at_ms"}, nil) || json.Unmarshal(raw, &in) != nil || !incidentID.MatchString(in.ID) || in.Expected <= 0 {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	err := s.Live.Change(0, "owner_incident_ack", func(tx *book.Tx) error {
		if err := r.Context().Err(); err != nil {
			return err
		}
		var window book.EventWindow
		for id := range tx.MigrationReceipts {
			window.Generation = id
		}
		if err := window.CheckState(tx.State); err != nil {
			return err
		}
		incident, open := openIncident(tx.State, in.ID, tx.At)
		key := "circuit_ack:" + in.ID
		if _, exists := tx.Signals[key]; exists || !open || incident.AtMS != in.Expected {
			return book.ErrDenied
		}
		tx.Put(book.Signal{ID: key, Kind: "circuit_ack", Ref: "circuit:" + in.ID, At: tx.At})
		return nil
	})
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, book.ErrDenied):
		w.WriteHeader(http.StatusForbidden)
	default:
		w.WriteHeader(http.StatusServiceUnavailable)
	}
}
