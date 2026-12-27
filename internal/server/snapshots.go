package server

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/names"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// A snapshot is a box that is never started (api.BoxSnapshot): it's claimed,
// stored, moved, restored and removed as a sleeping box is. It's made by a create
// of its own row (asSnapshot), and a box made from it is a copy (fromSnapshot).

// saveSnapshot saves box as the snapshot name. The box isn't woken or stopped.
func (s *Server) saveSnapshot(ctx context.Context, box, name string) (api.Snapshot, error) {
	var none api.Snapshot
	if !names.Valid(name) {
		return none, rpc.Errorf(rpc.Invalid, "invalid snapshot name %q: use up to %d lowercase letters, digits and hyphens, starting with a letter or digit", name, names.Max)
	}
	if err := s.checkNewName(name); err != nil {
		return none, err
	}
	if err := s.refuseCreating(ctx, box); err != nil {
		return none, err
	}
	if err := s.bringBack(ctx, box, nil); err != nil {
		return none, err
	}
	ctx, release, err := s.share(ctx, box, nil)
	if err != nil {
		return none, err
	}
	defer release()
	src, err := s.store.box(box)
	if err != nil {
		return none, err
	}
	if src.Kind != api.BoxWork {
		return none, rpc.Errorf(rpc.Invalid, "%s isn't a box you work in, so it can't be saved as a snapshot", box)
	}
	// What a fork of it would have to be granted, its disk may hold.
	had, err := s.store.boxCredentials(box)
	if err != nil {
		return none, err
	}
	if had == nil || len(had) > 0 {
		if err := s.allowGrant(ctx, keys.GrantProfile(had)); err != nil {
			return none, err
		}
	}
	n := &newBox{row: asSnapshot, source: src, taken: release, ForkParams: api.ForkParams{ID: name, Snapshot: true}}
	if n.meta, err = s.store.meta(box); err != nil {
		return none, err
	}
	n.meta.kind = api.BoxSnapshot
	if src.Environment != "" {
		if n.env, err = s.store.environment(src.Environment); err != nil {
			return none, err
		}
	}
	n.Egress, n.Domains, n.Inbound = s.store.boxNetwork(box)
	if n.Egress == "" {
		return none, noNetworkRecord(box)
	}
	n.Allow = s.store.boxAllow(box)
	n.then = func(_ context.Context, _ *workerConn, b api.Box) error {
		return s.store.recordSnapshot(name, src, had, b.Size)
	}
	if _, _, err := s.makeBox(ctx, n, io.Discard, io.Discard); err != nil {
		return none, err
	}
	return s.snapshot(name)
}

// recordSnapshot records what the snapshot name keeps of box src, with its logins,
// besides what every new box records. src may be deleted by now.
func (s *store) recordSnapshot(name string, src api.Box, logins []string, size int64) error {
	err := s.inTx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO snapshots (box_id, source, size_bytes) VALUES (?, ?, ?)`, name, src.ID, size); err != nil {
			return err
		}
		if logins != nil { // else it's unknown which its disk may hold
			if err := grantBox(tx.Exec, name, logins); err != nil {
				return err
			}
		}
		if src.Branch != "" {
			if err := setBoxGit(tx, name, src.Branch, src.Base); err != nil {
				return err
			}
		}
		_, err := tx.Exec(`UPDATE boxes SET path = ? WHERE id = ?`, src.Path, name)
		return err
	})
	if err == nil {
		s.changed()
	}
	return err
}

func (s *Server) snapshots() ([]api.Snapshot, error) {
	boxes, err := s.store.boxes()
	if err != nil {
		return nil, err
	}
	ws, err := s.store.workers()
	if err != nil {
		return nil, err
	}
	out := []api.Snapshot{}
	for _, b := range boxes {
		if b.Kind != api.BoxSnapshot || b.Creating != "" {
			continue
		}
		sn := api.Snapshot{Name: b.ID, Environment: b.Environment, Created: b.Created, VCPUs: b.VCPUs, MemMiB: b.MemMiB,
			InBucket: s.vault.Load() != nil && b.Uploaded >= b.Generation}
		if i := slices.IndexFunc(ws, func(w api.Worker) bool { return w.ID == b.Worker }); i >= 0 {
			if sn.Machine = ws[i].Name; ws[i].Gone {
				sn.Machine += " (lost)"
			}
		}
		// One that a machine brought back to a lead that had lost it has no such record.
		err := s.store.readDB.QueryRow(`SELECT source, size_bytes FROM snapshots WHERE box_id = ?`, b.ID).Scan(&sn.Box, &sn.SizeBytes)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		out = append(out, sn)
	}
	return out, nil
}

func (s *Server) snapshot(name string) (api.Snapshot, error) {
	all, err := s.snapshots()
	if err != nil {
		return api.Snapshot{}, err
	}
	if i := slices.IndexFunc(all, func(sn api.Snapshot) bool { return sn.Name == name }); i >= 0 {
		return all[i], nil
	}
	return api.Snapshot{}, rpc.Errorf(rpc.NotFound, "no snapshot %q", name)
}

// listSnapshots is the snapshots tok may see, of box and environment if named.
func (s *Server) listSnapshots(tok *api.APIToken, box, environment string) ([]api.Snapshot, error) {
	environment, err := s.resolveEnvironmentRef(environment)
	if err != nil {
		return nil, err
	}
	all, err := s.snapshots()
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(all, func(sn api.Snapshot) bool {
		return !tok.AllowsBox(sn.Name) || !tok.AllowsEnvironment(sn.Environment) ||
			box != "" && sn.Box != box || environment != "" && sn.Environment != environment
	}), nil
}

func (s *Server) snapshotRemovalTarget(name string) (api.Box, error) {
	b, err := s.store.box(name)
	if rpc.KindOf(err) == rpc.NotFound {
		return b, rpc.Errorf(rpc.NotFound, "no snapshot %q", name)
	}
	if err == nil && b.Kind != api.BoxSnapshot {
		return b, rpc.Errorf(rpc.NotFound, "%s is a box, not a snapshot: delete it as a box", name)
	}
	return b, err
}

// removeSnapshot deletes a snapshot, on its machine and in the bucket.
func (s *Server) removeSnapshot(ctx context.Context, name string) (pending string, err error) {
	if _, err := s.snapshotRemovalTarget(name); err != nil {
		return "", err
	}
	ctx, release, err := s.holdBox(ctx, name, errRemoved, holdRemove, "being deleted", nil)
	if err != nil {
		return "", err
	}
	defer release()
	// The name may have been given to a box meanwhile.
	if _, err := s.snapshotRemovalTarget(name); err != nil {
		return "", err
	}
	return s.removeBoxes(ctx, []string{name}, nil)
}

// saveSnapshotIdempotent is saveSnapshot for tok, run once per idempotency key: it
// needs what a fork of the box would, and the snapshot is a box's name to the token.
func (s *Server) saveSnapshotIdempotent(ctx context.Context, tok *api.APIToken, key string, p api.SnapshotParams) (api.Snapshot, int, bool, error) {
	var none api.Snapshot
	p.Box, p.Name = strings.TrimSpace(p.Box), strings.TrimSpace(p.Name)
	if !tok.AllowsBox(p.Box) || !tok.AllowsBox(p.Name) {
		return none, http.StatusForbidden, false, errors.New("forbidden")
	}
	if tok.Environment != "" {
		if src, err := s.store.box(p.Box); err != nil || !tok.AllowsEnvironment(src.Environment) {
			return none, http.StatusForbidden, false, errors.New("forbidden")
		}
	}
	return idempotentOp(ctx, s, api.OpSnapshot, p.Name, func(ctx context.Context) (api.Snapshot, int, bool, error) {
		return idempotent(s, tok, idemSaveSnapshot, key, p, func() (api.Snapshot, int, error) {
			sn, err := s.saveSnapshot(ctx, p.Box, p.Name)
			return sn, 0, err
		})
	})
}

func (s *Server) httpSaveSnapshot(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	req, err := decodeBody[api.SnapshotParams](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	sn, status, replayed, err := s.saveSnapshotIdempotent(r.Context(), tok, idempotencyKeyFromHeader(r), req)
	switch {
	case errors.Is(err, errIdempotencyMismatch):
		writeJSONErrorCode(w, status, "idempotency_mismatch", err.Error())
	case err != nil && status != 0:
		writeJSONError(w, status, err.Error())
	case err != nil:
		writeErr(w, err)
	default:
		if replayed {
			w.Header().Set(idempotentReplayHeader, "true")
		}
		writeJSON(w, http.StatusCreated, sn)
	}
}

func (s *Server) httpListSnapshots(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	out, err := s.listSnapshots(tok, r.URL.Query().Get("box"), r.URL.Query().Get("environment"))
	writeResult(w, http.StatusOK, out, err)
}

func (s *Server) httpGetSnapshot(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	out, err := s.snapshot(r.PathValue("name"))
	writeResult(w, http.StatusOK, out, err)
}

func (s *Server) httpDeleteSnapshot(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	name := r.PathValue("name")
	dryRun, _, ok := deleteQuery(w, r)
	if !ok {
		return
	}
	if dryRun {
		plan, err := s.snapshotDeletePlan(name)
		writeResult(w, http.StatusOK, plan, err)
		return
	}
	pending, err := s.removeSnapshot(r.Context(), name)
	writeResult(w, http.StatusOK, deletedHTTPResponse{Deleted: true, ID: name, Pending: pending}, err)
}
