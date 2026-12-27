package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/rpc"
)

func deletePlan() api.DeletePlan {
	return api.DeletePlan{Goes: []string{}, Lost: []string{}}
}

func checkDelete(plan api.DeletePlan, force bool) error {
	if plan.Blocked != "" || !force && len(plan.Lost) > 0 {
		return rpc.Errorf(rpc.Conflict, "%w", &plan)
	}
	return nil
}

func deleteQuery(w http.ResponseWriter, r *http.Request) (dryRun, force, ok bool) {
	query := r.URL.Query()
	for name, value := range map[string]*bool{"dry_run": &dryRun, "force": &force} {
		if query.Has(name) {
			var err error
			*value, err = strconv.ParseBool(query.Get(name))
			if err != nil {
				writeJSONError(w, http.StatusBadRequest, name+" must be a boolean")
				return false, false, false
			}
		}
	}
	return dryRun, force, true
}

type deleteRefusedHTTPResponse struct {
	Error string `json:"error"`
	Code  string `json:"code"`
	api.DeletePlan
}

func writeDeleteErr(w http.ResponseWriter, err error) {
	var plan *api.DeletePlan
	if errors.As(err, &plan) {
		writeJSON(w, http.StatusConflict, deleteRefusedHTTPResponse{Error: plan.Error(), Code: string(rpc.Conflict), DeletePlan: *plan})
		return
	}
	writeErr(w, err)
}

func (s *Server) boxDeletePlan(ctx context.Context, id string) (api.DeletePlan, error) {
	plan := deletePlan()
	b, err := s.store.box(id)
	if err != nil {
		return plan, err
	}
	if err := notVersion(b); err != nil {
		plan.Blocked = err.Error()
		return plan, nil
	}
	plan.Goes = append(plan.Goes, fmt.Sprintf("Deletes box %s, its disk, and its backups.", id))
	if b.Creating == api.CreatingSetup {
		return plan, nil
	}

	s.mu.Lock()
	git := s.gitStates[id]
	s.mu.Unlock()
	w, _ := s.worker(b.Worker)
	probe, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	if b.State == api.BoxRunning && w != nil {
		var status guestproto.Status
		if err := rpc.Call(probe, w.sess, api.BoxStatus, api.IDParams{ID: id}, &status); err != nil {
			// Refused without force, so a box that hangs can still be deleted.
			plan.Lost = append(plan.Lost, "This box doesn't answer, so what exists only in it can't be checked.")
			return plan, nil
		}
		git = guestproto.GitStatus{}
		if status.Git != nil {
			git = *status.Git
		}
	}
	var work []string
	if git.Unpushed > 0 {
		work = append(work, countOf(git.Unpushed, "unpushed commit"))
	}
	if git.Changes > 0 {
		work = append(work, countOf(git.Changes, "uncommitted file"))
	}
	if len(work) > 0 {
		plan.Lost = append(plan.Lost, fmt.Sprintf("Work only in this box: %s.", strings.Join(work, " and ")))
	}
	if b.Kind == api.BoxTemplate {
		var files map[string][]byte
		err := rpc.Errorf(rpc.Unreachable, "%s isn't running", id)
		if b.State == api.BoxRunning && w != nil {
			files, err = s.readBoxRecipe(probe, w, id)
		}
		if err != nil {
			plan.Lost = append(plan.Lost, "Any unsaved recipe changes will be lost. The recipe in this box could not be checked.")
			return plan, nil
		}
		digest := recipeDigest(files)
		saved, err := s.store.recipe(b.Environment, 0)
		if err != nil {
			return plan, err
		}
		if len(files) > 0 && digest != saved.digest {
			var exists bool
			err := s.store.readDB.QueryRow(`SELECT EXISTS(SELECT 1 FROM recipe_revisions WHERE environment_id = ? AND digest = ?)`,
				b.Environment, digest).Scan(&exists)
			if err != nil {
				return plan, err
			}
			if !exists {
				plan.Lost = append(plan.Lost, "Unsaved recipe changes will be lost.")
			}
		}
	}
	return plan, nil
}

func (s *Server) snapshotDeletePlan(name string) (api.DeletePlan, error) {
	plan := deletePlan()
	b, err := s.snapshotRemovalTarget(name)
	if err != nil {
		return plan, err
	}
	workers, err := s.store.workers()
	if err != nil {
		return plan, err
	}
	var copies string
	for _, w := range workers {
		if w.ID == b.Worker {
			copies = w.Name
			if w.Gone {
				copies += " (lost)"
			}
			break
		}
	}
	if s.vault.Load() != nil && b.Uploaded >= b.Generation && b.Creating == "" {
		if copies != "" {
			copies += " and "
		}
		copies += "the bucket"
	}
	line := fmt.Sprintf("Deletes snapshot %s.", name)
	if copies != "" {
		line = fmt.Sprintf("Deletes snapshot %s from %s.", name, copies)
	}
	plan.Goes = append(plan.Goes, line)
	return plan, nil
}

func (s *Server) templateVersionDeletePlan(v api.Template) (api.DeletePlan, error) {
	plan := deletePlan()
	plan.Goes = append(plan.Goes, fmt.Sprintf("Deletes template v%d and all its builds.", v.Version))
	if v.InUse {
		plan.Blocked = fmt.Sprintf("Template v%d is in use. Put another version in use first.", v.Version)
		return plan, nil
	}
	if n := s.forksInFlight()[v.Box]; n > 0 {
		plan.Lost = append(plan.Lost, fmt.Sprintf("The base needed to move or hand off %s in progress will be lost.", countOf(n, "fork")))
	}
	used, err := s.store.versionsInUse(v.Environment)
	if err != nil {
		return plan, err
	}
	if boxes := used[v.Version]; len(boxes) > 0 {
		plan.Lost = append(plan.Lost, fmt.Sprintf("The base needed to move or hand off these boxes will be lost: %s.", strings.Join(boxes, ", ")))
	}
	return plan, nil
}

func (s *Server) environmentDeletePlan(ctx context.Context, e api.Environment, force bool) (api.DeletePlan, []string, error) {
	plan := deletePlan()
	plan.Goes = append(plan.Goes, fmt.Sprintf("Deletes environment %s, its template box and versions, recipe and revisions, secret files, and history.", e.Slug))
	plan.Goes = append(plan.Goes, "Stops builds and boxes still being made in the environment.")
	ids, err := s.boxesToGo(e)
	if rpc.KindOf(err) == rpc.Conflict {
		plan.Blocked = err.Error()
		return plan, nil, nil
	}
	if err != nil {
		return plan, nil, err
	}
	if force {
		return plan, ids, nil
	}
	for _, id := range ids {
		b, err := s.store.box(id)
		if err != nil {
			return plan, nil, err
		}
		if b.Kind == api.BoxTemplate && b.ID == templateBoxID(e) {
			box, err := s.boxDeletePlan(ctx, id)
			if err != nil {
				return plan, nil, err
			}
			plan.Lost = append(plan.Lost, box.Lost...)
		}
	}
	return plan, ids, nil
}
