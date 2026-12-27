package server

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/config"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// An environment's recipe is the files its template is built from, kept here in
// numbered revisions. Builds read none of it from a repository: importing copies
// files from one into a new revision.

// recipeDir is where a box has its recipe, out of /workspace and its Git status.
const recipeDir = guestproto.RecipeDir

// maxRecipeBytes caps a recipe, which is the image's build context.
const maxRecipeBytes = 8 << 20

// recipe is one revision of an environment's recipe, 0 when it has none.
type recipe struct {
	revision int
	digest   string
	files    map[string][]byte
}

// recipeDigest identifies a recipe's files; "" for none.
func recipeDigest(files map[string][]byte) string {
	if len(files) == 0 {
		return ""
	}
	h := sha256.New()
	for _, name := range slices.Sorted(maps.Keys(files)) {
		fmt.Fprintf(h, "%s\x00%d\x00", name, len(files[name]))
		h.Write(files[name])
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

func contentDigest(content []byte) string { return fmt.Sprintf("%x", sha256.Sum256(content)) }

// loadRecipe reads a revision of an environment's recipe, the newest for 0.
func loadRecipe(q querier, environment string, revision int) (recipe, error) {
	r := recipe{files: map[string][]byte{}}
	var names string
	err := q.QueryRow(`SELECT revision, digest, files FROM recipe_revisions WHERE environment_id = ? AND (revision = ? OR ? = 0) ORDER BY revision DESC LIMIT 1`,
		environment, revision, revision).Scan(&r.revision, &r.digest, &names)
	if errors.Is(err, sql.ErrNoRows) {
		if revision > 0 {
			return r, rpc.Errorf(rpc.NotFound, "the recipe has no revision %d", revision)
		}
		return r, nil
	}
	if err != nil {
		return r, err
	}
	var digests map[string]string
	if err := json.Unmarshal([]byte(names), &digests); err != nil {
		return r, err
	}
	for name, digest := range digests {
		content := []byte{}
		if err := q.QueryRow(`SELECT content FROM recipe_contents WHERE environment_id = ? AND digest = ?`, environment, digest).Scan(&content); err != nil {
			return r, fmt.Errorf("recipe file %s: %w", name, err)
		}
		r.files[name] = content
	}
	return r, nil
}

func (s *store) recipe(environment string, revision int) (recipe, error) {
	return loadRecipe(s.readDB, environment, revision)
}

// editRecipe saves what edit makes of an environment's recipe as a new revision
// and counts the change. Files left as they were make none.
func (s *store) editRecipe(environment, note string, edit func(files map[string][]byte) error) (revision int, err error) {
	err = s.editEnvironment(environment, func(tx *sql.Tx) ([]string, error) {
		r, err := loadRecipe(tx, environment, 0)
		if err != nil {
			return nil, err
		}
		revision = r.revision
		if err := edit(r.files); err != nil {
			return nil, err
		}
		if err := checkRecipe(r.files); err != nil {
			return nil, err
		}
		digest := recipeDigest(r.files)
		if digest == r.digest {
			return nil, nil
		}
		revision++
		digests := map[string]string{}
		for name, content := range r.files {
			digests[name] = contentDigest(content)
			if _, err := tx.Exec(`INSERT OR IGNORE INTO recipe_contents (environment_id, digest, content) VALUES (?, ?, ?)`, environment, digests[name], content); err != nil {
				return nil, err
			}
		}
		names, _ := json.Marshal(digests)
		_, err = tx.Exec(`INSERT INTO recipe_revisions (environment_id, revision, note, digest, files, created) VALUES (?, ?, ?, ?, ?, ?)`,
			environment, revision, note, digest, string(names), time.Now().UTC())
		if err != nil {
			return nil, err
		}
		return []string{changedRecipe}, keepUpToDate(tx, environment, digest)
	})
	return revision, err
}

// keepUpToDate counts templates and boxes made from a recipe as having the
// change that's about to bring it back, unless they lack something else too.
func keepUpToDate(tx *sql.Tx, environment, digest string) error {
	for _, table := range []string{"templates", "box_meta"} {
		if _, err := tx.Exec(`UPDATE `+table+` SET config_version = (SELECT config_version + 1 FROM environments WHERE id = ?1)
			WHERE environment_id = ?1 AND recipe_digest = ?2 AND config_version > 0 AND config_version >=
				(SELECT COALESCE(MAX(c.value), 0) FROM environments e, json_each(e.config_changed) c WHERE e.id = ?1 AND c.key <> ?3)`,
			environment, digest, changedRecipe); err != nil {
			return err
		}
	}
	return nil
}

type recipeRevision struct {
	Revision int       `json:"revision"`
	Note     string    `json:"note" doc:"What made it, such as an edit or an import"`
	Files    []string  `json:"files"`
	Created  time.Time `json:"created"`
}

// recipeRevisions lists the revisions of an environment's recipe, newest first.
func (s *store) recipeRevisions(environment string) ([]recipeRevision, error) {
	return queryAll(s.readDB, `SELECT revision, note, files, created FROM recipe_revisions WHERE environment_id = ? ORDER BY revision DESC`,
		func(rows *sql.Rows) (recipeRevision, error) {
			var r recipeRevision
			var names string
			if err := rows.Scan(&r.Revision, &r.Note, &names, &r.Created); err != nil {
				return r, err
			}
			var digests map[string]string
			err := json.Unmarshal([]byte(names), &digests)
			r.Files = slices.AppendSeq([]string{}, maps.Keys(digests))
			slices.Sort(r.Files)
			return r, err
		}, environment)
}

// checkRecipe checks the files of a recipe about to be kept.
func checkRecipe(files map[string][]byte) error {
	total := 0
	for name, content := range files {
		if err := checkRecipePath(name); err != nil {
			return err
		}
		if total += len(content); total > maxRecipeBytes {
			return rpc.Errorf(rpc.Invalid, "the recipe is over %d MB; it's the image's build context, so keep large files out of it", maxRecipeBytes>>20)
		}
	}
	if text, ok := files["hutch.toml"]; ok {
		if _, err := config.Parse(config.Environment, "hutch.toml", text); err != nil {
			return rpc.Errorf(rpc.Invalid, "%v", err)
		}
	}
	return nil
}

func checkRecipePath(name string) error {
	if name == "" || name == "." || name != path.Clean(name) || path.IsAbs(name) || name == ".." || strings.HasPrefix(name, "../") ||
		strings.Contains(name, `\`) || strings.ContainsFunc(name, unicode.IsControl) {
		return rpc.Errorf(rpc.Invalid, "invalid recipe path %q: a file name, or a path below the recipe's folder", name)
	}
	return nil
}

type recipeHTTPResponse struct {
	Revision int      `json:"revision" doc:"The newest revision, 0 before anything was saved"`
	Files    []string `json:"files"`
}

func (s *Server) httpRecipe(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	e, ok := s.pathEnvironment(w, r, tok)
	if !ok {
		return
	}
	rec, err := s.store.recipe(e.ID, 0)
	out := recipeHTTPResponse{Revision: rec.revision, Files: slices.AppendSeq([]string{}, maps.Keys(rec.files))}
	slices.Sort(out.Files)
	writeResult(w, http.StatusOK, out, err)
}

type recipeFileHTTPResponse struct {
	Path     string `json:"path"`
	Revision int    `json:"revision"`
	Text     string `json:"text" doc:"Empty when the file isn't there, or is binary"`
	SHA      string `json:"sha" doc:"The version read, to send back when saving; empty when the file isn't there"`
	Binary   bool   `json:"binary,omitempty" doc:"The file isn't text"`
}

func (s *Server) httpRecipeFile(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	e, ok := s.pathEnvironment(w, r, tok)
	if !ok {
		return
	}
	q := r.URL.Query()
	revision := 0
	if v := q.Get("revision"); v != "" {
		var err error
		if revision, err = strconv.Atoi(v); err != nil || revision < 1 {
			writeJSONError(w, http.StatusBadRequest, "revision must be a positive number")
			return
		}
	}
	out, err := s.recipeFile(e.ID, q.Get("path"), revision)
	writeResult(w, http.StatusOK, out, err)
}

// recipeFile reads a file of an environment's recipe at a revision, 0 for the newest.
func (s *Server) recipeFile(id, name string, revision int) (recipeFileHTTPResponse, error) {
	out := recipeFileHTTPResponse{Path: name}
	if err := checkRecipePath(name); err != nil {
		return out, err
	}
	r, err := s.store.recipe(id, revision)
	if err != nil {
		return out, err
	}
	out.Revision = r.revision
	content, ok := r.files[name]
	if !ok {
		return out, nil
	}
	out.SHA = contentDigest(content)
	if out.Binary = !utf8.Valid(content); !out.Binary {
		out.Text = string(content)
	}
	return out, nil
}

type recipeFileHTTPRequest struct {
	Path string `json:"path" doc:"The file's name, such as on-create.sh"`
	Text string `json:"text"`
	SHA  string `json:"sha,omitempty" doc:"The version this edit started from; empty for a new file. A file changed since is a 409"`
}

type recipeSavedHTTPResponse struct {
	Revision int    `json:"revision"`
	SHA      string `json:"sha" doc:"The file's new version"`
}

func (s *Server) httpRecipeFileSave(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	req, err := decodeBody[recipeFileHTTPRequest](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	e, ok := s.pathEnvironment(w, r, tok)
	if !ok {
		return
	}
	out, err := s.saveRecipeFile(e.ID, req)
	writeResult(w, http.StatusOK, out, err)
}

func (s *Server) saveRecipeFile(id string, req recipeFileHTTPRequest) (recipeSavedHTTPResponse, error) {
	out := recipeSavedHTTPResponse{SHA: contentDigest([]byte(req.Text))}
	var err error
	out.Revision, err = s.store.editRecipe(id, "Edited "+req.Path, func(files map[string][]byte) error {
		have := ""
		if content, ok := files[req.Path]; ok {
			have = contentDigest(content)
		}
		if have != req.SHA {
			return rpc.Errorf(rpc.Conflict, "%s has changed since it was read", req.Path)
		}
		files[req.Path] = []byte(req.Text)
		return nil
	})
	return out, err
}

func (s *Server) httpRecipeFileDelete(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	e, ok := s.pathEnvironment(w, r, tok)
	if !ok {
		return
	}
	name := r.URL.Query().Get("path")
	_, err := s.store.editRecipe(e.ID, "Deleted "+name, func(files map[string][]byte) error {
		if _, ok := files[name]; !ok {
			return rpc.Errorf(rpc.NotFound, "the recipe has no %s", name)
		}
		delete(files, name)
		return nil
	})
	writeResult(w, http.StatusOK, deletedHTTPResponse{Deleted: true}, err)
}

func (s *Server) httpRecipeRevisions(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	e, ok := s.pathEnvironment(w, r, tok)
	if !ok {
		return
	}
	out, err := s.store.recipeRevisions(e.ID)
	if out == nil {
		out = []recipeRevision{}
	}
	writeResult(w, http.StatusOK, out, err)
}

type recipeRestoreHTTPRequest struct {
	Revision int `json:"revision" doc:"The revision whose files to use again, as a new revision"`
}

func (s *Server) httpRecipeRestore(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	req, err := decodeBody[recipeRestoreHTTPRequest](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	e, ok := s.pathEnvironment(w, r, tok)
	if !ok {
		return
	}
	out, err := s.restoreRecipe(e.ID, req.Revision)
	writeResult(w, http.StatusOK, out, err)
}

func (s *Server) restoreRecipe(id string, revision int) (recipeHTTPResponse, error) {
	var out recipeHTTPResponse
	if revision < 1 {
		return out, rpc.Errorf(rpc.Invalid, "revision must be a positive number")
	}
	old, err := s.store.recipe(id, revision)
	if err != nil {
		return out, err
	}
	out.Files = slices.Sorted(maps.Keys(old.files))
	out.Revision, err = s.store.editRecipe(id, fmt.Sprintf("Restored r%d", revision), func(files map[string][]byte) error {
		clear(files)
		maps.Copy(files, old.files)
		return nil
	})
	return out, err
}

type recipeImportHTTPRequest struct {
	Repo        string            `json:"repo,omitempty" doc:"Copy the .hutch/ folder of this GitHub repository"`
	Ref         string            `json:"ref,omitempty" doc:"The branch, tag or commit to read it at; the default branch without it"`
	TemplateBox bool              `json:"template_box,omitempty" doc:"Copy the recipe folder of the environment's template box, where its setup agent writes"`
	Contents    map[string][]byte `json:"contents,omitempty" doc:"Copy these files: path to content in base64"`
	Paths       []string          `json:"paths,omitempty" doc:"The files to copy; all of them without it"`
	Preview     bool              `json:"preview,omitempty" doc:"Say what would be copied and save nothing"`
}

type recipeImportFile struct {
	Path   string `json:"path"`
	Size   int    `json:"size"`
	Status string `json:"status" doc:"new, changed (it replaces the recipe's) or same"`
}

type recipeImportHTTPResponse struct {
	Revision int                `json:"revision" doc:"The recipe's newest revision, the import's unless it was a preview"`
	Files    []recipeImportFile `json:"files"`
}

func (s *Server) httpRecipeImport(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	req, err := decodeBody[recipeImportHTTPRequest](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	e, ok := s.pathEnvironment(w, r, tok)
	if !ok {
		return
	}
	out, err := s.importRecipe(r.Context(), e, req)
	writeResult(w, http.StatusOK, out, err)
}

// importRecipe copies files into an environment's recipe, whole: one it has
// already is replaced, and those the import lacks stay.
func (s *Server) importRecipe(ctx context.Context, e api.Environment, req recipeImportHTTPRequest) (recipeImportHTTPResponse, error) {
	out := recipeImportHTTPResponse{Files: []recipeImportFile{}}
	files, note, err := s.importSource(ctx, e, req)
	if err != nil {
		return out, err
	}
	if len(req.Paths) > 0 {
		for _, name := range req.Paths {
			if _, ok := files[name]; !ok {
				return out, rpc.Errorf(rpc.NotFound, "there is no %s to import", name)
			}
		}
		maps.DeleteFunc(files, func(name string, _ []byte) bool { return !slices.Contains(req.Paths, name) })
	}
	have, err := s.store.recipe(e.ID, 0)
	if err != nil {
		return out, err
	}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		f := recipeImportFile{Path: name, Size: len(files[name]), Status: "new"}
		if old, ok := have.files[name]; ok {
			f.Status = "changed"
			if bytes.Equal(old, files[name]) {
				f.Status = "same"
			}
		}
		out.Files = append(out.Files, f)
	}
	if out.Revision = have.revision; req.Preview {
		return out, nil
	}
	out.Revision, err = s.store.editRecipe(e.ID, note, func(have map[string][]byte) error {
		maps.Copy(have, files)
		return nil
	})
	return out, err
}

func (s *Server) importSource(ctx context.Context, e api.Environment, req recipeImportHTTPRequest) (files map[string][]byte, note string, err error) {
	repo, ref := strings.TrimSpace(req.Repo), strings.TrimSpace(req.Ref)
	switch {
	case repo != "" && !req.TemplateBox && req.Contents == nil:
		if repo, err = normalizeRepo(repo); err != nil {
			return nil, "", rpc.Errorf(rpc.Invalid, "%v", err)
		}
		note = "Imported from " + strings.TrimPrefix(repo, "github.com/")
		if ref != "" {
			note += " at " + ref
		}
		files, err = s.recipeOnGitHub(ctx, repo, ref, e.GitHub)
	case req.TemplateBox && repo == "" && req.Contents == nil:
		note = "Saved from the template box"
		files, err = s.recipeInBox(ctx, templateBoxID(e))
	case req.Contents != nil && repo == "" && !req.TemplateBox:
		files, note = maps.Clone(req.Contents), "Imported from a folder"
	default:
		err = rpc.Errorf(rpc.Invalid, "import from one of repo, template_box and contents")
	}
	if err == nil && len(files) == 0 {
		err = rpc.Errorf(rpc.NotFound, "there are no recipe files to import")
	}
	return files, note, err
}

// recipeInBox reads the recipe folder of a box.
func (s *Server) recipeInBox(ctx context.Context, box string) (map[string][]byte, error) {
	if _, err := s.store.box(box); err != nil {
		return nil, rpc.Errorf(rpc.NotFound, "there is no template box %s", box)
	}
	w, err := s.awake(ctx, box)
	if err != nil {
		return nil, err
	}
	return s.readBoxRecipe(ctx, w, box)
}

// readBoxRecipe is the recipe folder of a running box, empty in one whose build
// hasn't put it there.
func (s *Server) readBoxRecipe(ctx context.Context, w *workerConn, box string) (map[string][]byte, error) {
	// The box's code can write anything there, so no more is read than a recipe holds.
	read := "[ -e " + recipeDir + " ] || exit 0; exec tar -C " + recipeDir + " -cf - ."
	out, err := s.diagnosticOutput(ctx, w, box, []string{"sh", "-c", read}, 2*maxRecipeBytes)
	if err != nil {
		return nil, fmt.Errorf("read the template box's recipe: %w", err)
	}
	files := map[string][]byte{}
	for tr := tar.NewReader(bytes.NewReader(out)); ; {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return files, nil
		}
		if err != nil {
			return nil, fmt.Errorf("read the template box's recipe: %w", err)
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		if files[path.Clean(h.Name)], err = io.ReadAll(tr); err != nil {
			return nil, err
		}
	}
}

// recipeOnGitHub reads the .hutch/ folder of a repository at ref. It asks as
// reachRepo says: GitHub answers 404 for a repository the account can't see, a
// ref that isn't there and a missing folder alike, so the first two are ruled
// out before.
func (s *Server) recipeOnGitHub(ctx context.Context, repo, ref, login string) (map[string][]byte, error) {
	r, err := s.reachRepo(ctx, repo, login)
	if err != nil {
		return nil, err
	}
	token, query := r.account.Secret.Real, ""
	if ref != "" {
		var commit struct{}
		switch status, _, err := githubGet(ctx, token, r.path+"/commits/"+url.PathEscape(ref), &commit); {
		case status == http.StatusNotFound || status == http.StatusUnprocessableEntity:
			return nil, rpc.Errorf(rpc.NotFound, "the repository has no branch, tag or commit %q", ref)
		case err != nil:
			return nil, err
		}
		query = "?ref=" + url.QueryEscape(ref)
	}
	files, total := map[string][]byte{}, 0
	for dirs := []string{""}; len(dirs) > 0; dirs = dirs[1:] {
		var entries []struct {
			Name string `json:"name"`
			Type string `json:"type"`
			SHA  string `json:"sha"`
			Size int    `json:"size"`
		}
		status, _, err := githubGet(ctx, token, r.path+"/contents/.hutch"+escapePath(dirs[0])+query, &entries)
		if status == http.StatusNotFound {
			return nil, rpc.Errorf(rpc.NotFound, "%s has no .hutch/ folder there", repo)
		}
		if err != nil {
			return nil, err
		}
		for _, f := range entries {
			name := dirs[0] + "/" + f.Name
			switch f.Type {
			case "dir":
				dirs = append(dirs, name)
			case "file": // not a symlink or submodule
				if total += f.Size; total > maxRecipeBytes {
					return nil, rpc.Errorf(rpc.Invalid, ".hutch/ is over %d MB", maxRecipeBytes>>20)
				}
				var blob struct {
					Content string `json:"content"`
				}
				if _, _, err := githubGet(ctx, token, r.path+"/git/blobs/"+f.SHA, &blob); err != nil {
					return nil, err
				}
				if files[name[1:]], err = base64.StdEncoding.DecodeString(strings.ReplaceAll(blob.Content, "\n", "")); err != nil {
					return nil, errors.New("GitHub's answer can't be read")
				}
			}
		}
	}
	return files, nil
}

// escapePath escapes a path for a URL, keeping its slashes.
func escapePath(p string) string { return strings.ReplaceAll(url.PathEscape(p), "%2F", "/") }
