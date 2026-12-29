package server

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// Model lists (models.list, GET /v1/models, hutch models, hutch_list_models):
// for each agent's logins and each custom provider, the models it offers and
// which agents can run them. They come from, in order: the agent's own list
// command, run in the default template when it's built; the provider's model
// list, fetched here with the sealed key, of which only the IDs come back; and
// the adapter's models, when neither is there, and for the agent's own aliases.

const (
	agentModelsPrefix = "models/"
	// A provider's list is reused this long, so a page asking for it doesn't
	// wait on the provider each time; a failure, for less.
	modelsTTL     = 5 * time.Minute
	modelsFailTTL = time.Minute
)

type modelsCache struct {
	mu       sync.Mutex
	m        map[string]cachedModels
	inFlight map[string]bool
}

func (c *modelsCache) startSignInList(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.inFlight[key] {
		return false
	}
	if c.inFlight == nil {
		c.inFlight = map[string]bool{}
	}
	c.inFlight[key] = true
	return true
}

func (c *modelsCache) finishSignInList(key string) {
	c.mu.Lock()
	delete(c.inFlight, key)
	c.mu.Unlock()
}

type cachedModels struct {
	at  time.Time
	ids []string
	err error
}

type modelSource struct {
	cacheKey string
	protocol string // anthropic, openai or gemini
	baseURL  string
	header   string // the header the key goes in; empty means a bearer token
	key      string
	// then, when set, follows the provider's models in place of the list's
	// fallback: an agent's aliases without the catalog's models.
	then []api.Model
}

// modelLists is the models of a credential profile's logins and providers
// ("" is the default profile).
func (s *Server) modelLists(ctx context.Context, profile string) (api.ModelsResult, error) {
	set := s.adapters()
	prof, err := s.resolveProfile(profile)
	if err == nil {
		err = s.allowProfile(ctx, prof)
	}
	if err != nil {
		return api.ModelsResult{}, err
	}
	s.keysMu.Lock()
	lists, sources, err := s.modelListsLocked(prof, set)
	s.keysMu.Unlock()
	if err != nil {
		return api.ModelsResult{}, err
	}
	var wg sync.WaitGroup
	for i, src := range sources {
		if src == nil {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.fillModelList(ctx, &lists[i], src)
		}()
	}
	wg.Wait()
	for i := range lists {
		lists[i].Models = dedupModels(lists[i].Models)
	}
	return api.ModelsResult{Providers: groupModels(lists, set), Lists: lists}, nil
}

// fillModelList puts src's own models in l, or notes why it can't.
func (s *Server) fillModelList(ctx context.Context, l *api.ModelList, src *modelSource) {
	ids, err := s.cachedProviderModels(ctx, src)
	if err != nil {
		if l.Source != "catalog" {
			l.Source = "adapter"
		}
		l.Note = src.protocol + " model list unavailable: " + err.Error()
		return
	}
	l.Source, l.Note = "provider", ""
	if l.Kind == "provider" {
		// The adapters' models are agents' own names, not a gateway's.
		l.Models = tagModels(ids, l.Agents)
		return
	}
	// After a login's list come the aliases its agent defines.
	then := l.Models
	if src.then != nil {
		then = src.then
	}
	l.Models = append(tagModels(ids, l.Agents), then...)
}

// threadEffort is the reasoning effort agent starts at: asked, else profile's,
// and a refusal when the model is known not to take it. resumed is a session
// being continued, whose model is its own.
func (s *Server) threadEffort(ctx context.Context, profile, agent, provider, model, asked string, resumed bool) (string, error) {
	asked = strings.TrimSpace(asked)
	if err := checkEffortWord(asked); err != nil {
		return "", err
	}
	prof, err := s.resolveProfile(profile)
	if err != nil {
		return "", err
	}
	effort := cmp.Or(asked, s.profileEffort(prof, agent))
	a := s.adapters()[agent]
	if effort == "" || a == nil {
		return effort, nil
	}
	if a.ReasoningEffort == "" {
		return "", rpc.Errorf(rpc.Invalid, "%s has no reasoning effort setting", agent)
	}
	var choice providerChoice
	if provider != "" || model != "" {
		if choice, err = s.resolveProvider(prof, a, provider, model); err != nil {
			return "", err
		}
	}
	if choice.native {
		launch, err := nativeLaunch(a, choice, model)
		if err != nil {
			return "", err
		}
		model = launch.model
	}
	if model == "" {
		switch {
		case !a.EffortInModel():
			return effort, nil
		case resumed && asked == "":
			return "", nil
		}
		return "", rpc.Errorf(rpc.Invalid, "%s takes a reasoning effort as part of its model: name the model too", agent)
	}
	levels, err := s.modelEfforts(ctx, prof, a, choice, model)
	if err != nil {
		return "", err
	}
	if len(levels) > 0 && !slices.Contains(levels, effort) {
		return "", rpc.Errorf(rpc.Invalid, "%s model %s doesn't take reasoning effort %q: it takes %s", agent, model, effort, strings.Join(levels, ", "))
	}
	return effort, nil
}

// modelEfforts is the levels model takes when a runs it with choice, as the
// model lists have them; none when they can't be read.
func (s *Server) modelEfforts(ctx context.Context, prof string, a *agents.Adapter, choice providerChoice, model string) ([]string, error) {
	s.keysMu.Lock()
	lists, sources, err := s.modelListsLocked(prof, s.adapters())
	s.keysMu.Unlock()
	if err != nil {
		return nil, err
	}
	endpoint := choice.id != "" && !choice.native
	var levels []string
	for i, l := range lists {
		if endpoint && l.Name != "provider/"+choice.id || !endpoint && (l.Kind == "provider" || l.Agents[0] != a.Name) {
			continue
		}
		if sources[i] != nil {
			s.fillModelList(ctx, &l, sources[i])
		}
		for _, m := range dedupModels(l.Models) {
			if endpoint && m.ID == strings.TrimPrefix(model, choice.id+"/") ||
				!endpoint && (m.ID == model || m.ID == choice.id+"/"+model) {
				levels = union(levels, m.ReasoningEfforts[a.Name])
			}
		}
	}
	return levels, nil
}

// checkEffortWord refuses what isn't one word: the level goes to the agent
// unchanged, on its command line or in its config.
func checkEffortWord(effort string) error {
	if strings.ContainsAny(effort, " \t\r\n,#\"'\\") {
		return rpc.Errorf(rpc.Invalid, "%q isn't a reasoning effort", effort)
	}
	return nil
}

// modelListsLocked builds every list from what's stored, with the adapter's
// models in it, and the provider each one still needs fetching from. The
// caller holds keysMu.
func (s *Server) modelListsLocked(prof string, set agents.Set) ([]api.ModelList, []*modelSource, error) {
	recs, err := s.authRecords(prof)
	if err != nil {
		return nil, nil, err
	}
	reals := map[string]string{}
	for _, a := range set.Sorted() {
		if !a.Agent() {
			continue
		}
		keyed, err := s.providerKeyRecords(prof, a, reals)
		if err != nil {
			return nil, nil, err
		}
		recs = append(recs, keyed...)
	}
	oauthLogins, err := s.profileLogins(prof)
	if err != nil {
		return nil, nil, err
	}
	recByID := map[string]authRecord{}
	for _, r := range recs {
		recByID[r.ID] = r
	}

	lists := []api.ModelList{}
	var sources []*modelSource
	add := func(l api.ModelList, src *modelSource) {
		lists = append(lists, l)
		sources = append(sources, src)
	}
	for _, a := range set.Sorted() {
		if !a.Agent() {
			continue
		}
		own, note := s.agentModels(a)
		// What the agent itself says its models take, whoever lists them.
		levels := own
		source := "agent"
		if a.ModelsFrom != nil {
			own, note = s.catalogModels(set, a)
			source = "catalog"
		}
		tag := func(ids []string) []api.Model { return withEfforts(tagModels(ids, []string{a.Name}), a.Name, levels) }
		base := func(name, kind string) api.ModelList {
			l := api.ModelList{Name: name, Kind: kind, Agents: []string{a.Name}, Source: "adapter", Note: note, Models: tag(a.Models)}
			if len(own) > 0 {
				l.Source, l.Note = source, ""
				l.Models = append(tag(own), l.Models...)
			}
			return l
		}
		logins := 0
		if _, ok := recByID[a.Name]; !ok {
			if _, ok := oauthLogins[a.Name]; ok {
				logins++
				// A subscription sign-in is the agent's own: hutchd doesn't call the
				// provider with it, so the list is the agent's as signed in, else the
				// template's or the adapter's.
				l := base(a.Name, "oauth")
				if label, ok := s.activeSignInLabel(prof, a.Name); ok {
					if ids := s.storedSignInModels(prof, a.Name, label).IDs; len(ids) > 0 {
						l.Source, l.Note = "agent", ""
						// The account's own levels, over the template's.
						l.Models = append(tagModels(ids, l.Agents), tag(a.Models)...)
					}
				}
				add(l, nil)
			}
		}
		for _, r := range recs {
			if r.Kind != "api_key" || r.Adapter != a.Name {
				continue
			}
			logins++
			l := base(r.ID, r.Kind)
			var src *modelSource
			if len(own) == 0 || source == "catalog" {
				src = s.recordModelSource(r, a, reals[r.ID])
				if src != nil {
					l.Protocol = src.protocol
					if len(own) > 0 {
						// The key's own list replaces the catalog's.
						src.then = tag(a.Models)
					}
				}
			}
			add(l, src)
		}
		if logins == 0 {
			add(base(a.Name, "agent"), nil)
		}
	}
	for _, r := range recs {
		if r.Kind != "provider" || r.Protocol == "http" {
			continue
		}
		l := api.ModelList{Name: r.ID, Kind: r.Kind, Protocol: r.Protocol, Agents: []string{}, Source: "adapter", Models: []api.Model{}}
		for _, a := range set.Sorted() {
			if a.Agent() && slices.Contains(a.Protocols, r.Protocol) {
				l.Agents = append(l.Agents, a.Name)
				l.Models = append(l.Models, tagModels(a.Models, []string{a.Name})...)
			}
		}
		add(l, s.recordModelSource(r, nil, ""))
	}
	// Built-in providers agents reach through an endpoint, as they do a custom one.
	for _, id := range slices.Sorted(maps.Keys(builtinProviderSpecs)) {
		bp := builtinProviderSpecs[id]
		l := api.ModelList{Name: "provider/" + id, Kind: "provider", Agents: []string{}, Source: "adapter", Models: []api.Model{}}
		for _, a := range set.Sorted() {
			if a.Agent() && !nativeProvider(a, id) && endpointProtocol(a, bp, "") != "" {
				l.Agents = append(l.Agents, a.Name)
			}
		}
		key, _, err := s.providerCredential(prof, id, "")
		if err != nil {
			return nil, nil, err
		}
		if len(l.Agents) == 0 || key.Value == "" {
			continue
		}
		l.Protocol = "openai"
		if bp.Endpoints[l.Protocol] == "" {
			l.Protocol = "anthropic"
		}
		add(l, s.recordModelSource(authRecord{ID: "providers/" + id, Kind: l.Kind, Profile: prof, Protocol: l.Protocol, BaseURL: bp.Endpoints[l.Protocol]}, nil, key.Value))
	}
	return lists, sources, nil
}

// providerKeyRecords is a's own API key, stored as its provider's key, named as
// model lists name it (the agent); its value goes in reals. Nothing while the
// agent uses its sign-in.
func (s *Server) providerKeyRecords(prof string, a *agents.Adapter, reals map[string]string) ([]authRecord, error) {
	provider := providerForKey(a, a.Name)
	if provider == "" {
		return nil, nil
	}
	key, err := s.providerKey(prof, provider)
	if err != nil || key.Value == "" {
		return nil, err
	}
	if _, active, err := s.heldCredentials(prof, a); err != nil || active == agents.CredentialSignIn {
		return nil, err
	}
	reals[a.Name] = key.Value
	return []authRecord{{ID: a.Name, Kind: "api_key", Adapter: a.Name, Profile: prof, Header: a.APIKey.Header, Hosts: key.Hosts}}, nil
}

// recordModelSource is where an API-key login of a, or a provider (a nil),
// lists its models, with its sealed key; nil when Hutch doesn't know.
func (s *Server) recordModelSource(r authRecord, a *agents.Adapter, real string) *modelSource {
	if real == "" {
		secs, err := s.authSecrets(r.Profile, r.ID)
		if err != nil || len(secs) == 0 {
			return nil
		}
		real = secs[0].Real
	}
	if real == "" {
		return nil
	}
	tag := sha256.Sum256([]byte(real))
	src := &modelSource{cacheKey: fmt.Sprintf("%s:%s@%s/%x", r.Profile, r.ID, r.Updated, tag[:6]), protocol: r.Protocol, baseURL: r.BaseURL, header: r.Header, key: real}
	if r.Kind == "api_key" {
		if a == nil || a.APIKey == nil || len(a.APIKey.Hosts) == 0 {
			return nil
		}
		host := a.APIKey.Hosts[0]
		src.baseURL = cmp.Or(r.BaseURL, "https://"+host)
		switch {
		case strings.HasSuffix(host, "anthropic.com"):
			src.protocol = "anthropic"
		case strings.HasSuffix(host, "openai.com"):
			src.protocol = "openai"
		case host == "generativelanguage.googleapis.com":
			src.protocol = "gemini"
		default:
			return nil
		}
	}
	return src
}

// agentModels is a's own list, from the default template, or why there's none.
func (s *Server) agentModels(a *agents.Adapter) ([]string, string) {
	if a.ListModels == "" {
		return nil, "the agent has no list of its own"
	}
	p, err := s.store.layerPart(agentModelsPrefix + a.Name)
	if err == nil && len(p.content) > 0 {
		var ids []string
		if json.Unmarshal(p.content, &ids) == nil && len(ids) > 0 {
			return ids, ""
		}
	}
	return nil, "the agent's own list comes from the default template, which hasn't listed it yet"
}

// catalogModels is a's list from other agents' own lists (models_from): the
// IDs under its prefix that every one of them with a list names, in the first
// one's order, or why there's none.
func (s *Server) catalogModels(set agents.Set, a *agents.Adapter) ([]string, string) {
	var ids []string
	lists := 0
	for _, name := range a.ModelsFrom.Agents {
		from := set[name]
		if from == nil {
			continue
		}
		own, _ := s.agentModels(from)
		if len(own) == 0 {
			continue
		}
		var named []string
		for _, line := range own {
			id, _, _ := strings.Cut(line, "\t")
			if rest, ok := strings.CutPrefix(id, a.ModelsFrom.Prefix); ok && rest != "" {
				named = append(named, rest)
			}
		}
		if lists == 0 {
			ids = named
		} else {
			ids = slices.DeleteFunc(ids, func(id string) bool { return !slices.Contains(named, id) })
		}
		lists++
	}
	if len(ids) == 0 {
		return nil, "its list comes from " + strings.Join(a.ModelsFrom.Agents, " and ") + ", which the default template hasn't listed yet"
	}
	return ids, ""
}

// recordAgentModels runs each installed agent's own list command in the
// default template box and keeps what it prints. A failure only leaves that
// agent on its adapter's models.
func (s *Server) recordAgentModels(ctx context.Context, w *workerConn, box string, out io.Writer) {
	set := s.adapters()
	install, _ := s.agentsToInstall(set)
	for _, a := range install {
		if a.ListModels == "" {
			continue
		}
		ids, err := s.runModelList(ctx, w, box, a.ListModels)
		if err == nil && len(ids) == 0 {
			err = fmt.Errorf("it listed none")
		}
		if err != nil {
			fmt.Fprintf(out, "%s: no model list: %v\n", a.Name, err)
			log.Printf("default template: %s model list: %v", a.Name, err)
			continue
		}
		data, _ := json.Marshal(ids)
		if _, _, err := s.store.putLayerPart(agentModelsPrefix+a.Name, -1, data); err != nil {
			log.Printf("default template: store %s models: %v", a.Name, err)
		}
	}
}

// signInModelsAge is how long a sign-in's recorded list is kept before the
// next thread on it lists again.
const signInModelsAge = time.Hour

type signInModels struct {
	At  time.Time `json:"at"`
	IDs []string  `json:"ids"`
}

func signInModelsSlot(label string) string {
	if label == "" {
		return primaryAccount
	}
	return accountSlot(label)
}

func signInModelsPart(profile, agent, label string) string {
	return profileParts(profile) + "models/" + agent + "/" + signInModelsSlot(label)
}

// activeSignInLabel returns the active sign-in's account label, and whether one
// is stored. Called with keysMu held.
func (s *Server) activeSignInLabel(profile, agent string) (string, bool) {
	in, err := s.loadSignIn(profile, agent, primaryAccount)
	if err != nil || in == nil {
		return "", false
	}
	return in.label, true
}

type signInListTask struct {
	w     *workerConn
	box   string
	prof  string
	agent string
	label string
	part  string
	cmd   string
}

func (s *Server) prepareSignInModelList(w *workerConn, box, agent string) *signInListTask {
	if w == nil || box == "" {
		return nil
	}
	a := s.adapters()[agent]
	if a == nil || a.SignInListModels == "" {
		return nil
	}
	prof := s.boxProfile(box)
	if prof == "" {
		return nil
	}
	if creds, err := s.store.boxCredentials(box); err != nil || !keys.Granted(creds, profLogin(prof, agent)) {
		return nil
	}
	s.keysMu.Lock()
	uses, err := s.usesSignIn(prof, a, signInProvider(a))
	label, ok := "", false
	if err == nil && uses {
		label, ok = s.activeSignInLabel(prof, agent)
	}
	fresh := ok && s.storedSignInModels(prof, agent, label).At.After(time.Now().Add(-signInModelsAge))
	s.keysMu.Unlock()
	if !ok || fresh {
		return nil
	}
	part := signInModelsPart(prof, agent, label)
	if !s.models.startSignInList(part) {
		return nil
	}
	return &signInListTask{w: w, box: box, prof: prof, agent: agent, label: label, part: part, cmd: a.SignInListModels}
}

func (s *Server) runSignInModelList(t *signInListTask) {
	defer s.models.finishSignInList(t.part)
	ids, err := s.runModelList(context.Background(), t.w, t.box, t.cmd)
	if err != nil || len(ids) == 0 {
		log.Printf("models: %s's sign-in list in %s: %v (%d listed)", t.agent, t.box, err, len(ids))
		return
	}
	s.keysMu.Lock()
	curLabel, stillOK := s.activeSignInLabel(t.prof, t.agent)
	if !stillOK || curLabel != t.label {
		s.keysMu.Unlock()
		return
	}
	data, _ := json.Marshal(signInModels{At: time.Now(), IDs: ids})
	_, _, err = s.store.putLayerPart(t.part, -1, data)
	s.keysMu.Unlock()
	if err != nil {
		log.Printf("models: store %s's sign-in list: %v", t.agent, err)
	}
}

// recordSignInModels lists agent's models in box as its sign-in offers them,
// when the box's profile has the agent on its sign-in. The default template
// has no sign-in, and hutchd never calls a provider with one, so a box that
// does is the only place the list comes from. It runs in the background.
func (s *Server) recordSignInModels(w *workerConn, box, agent string) {
	if task := s.prepareSignInModelList(w, box, agent); task != nil {
		go s.runSignInModelList(task)
	}
}

// recordBoxSignInModels lists every granted agent's sign-in models in box,
// one after another in a single background goroutine so agent CLIs don't
// contend for memory inside the box on boot or wake.
func (s *Server) recordBoxSignInModels(w *workerConn, box string) {
	if w == nil || box == "" {
		return
	}
	set := s.adapters()
	var tasks []*signInListTask
	for _, a := range set.Sorted() {
		if a.SignInListModels != "" {
			if task := s.prepareSignInModelList(w, box, a.Name); task != nil {
				tasks = append(tasks, task)
			}
		}
	}
	if len(tasks) == 0 {
		return
	}
	go func() {
		for _, task := range tasks {
			s.runSignInModelList(task)
		}
	}()
}

func (s *Server) recordProfileSignInModels(ctx context.Context, prof, agent string) {
	set := s.adapters()
	if set[agent] == nil || set[agent].SignInListModels == "" {
		return
	}
	boxes, err := s.store.boxes()
	if err != nil {
		return
	}
	login := profLogin(prof, agent)
	for _, b := range boxes {
		if b.State != api.BoxRunning {
			continue
		}
		creds, err := s.store.boxCredentials(b.ID)
		if err != nil || !keys.Granted(creds, login) {
			continue
		}
		w, err := s.worker(b.Worker)
		if err != nil || !s.proxied(ctx, w, b.ID) {
			continue
		}
		s.recordSignInModels(w, b.ID, agent)
		return
	}
}

func (s *Server) storedSignInModels(profile, agent, label string) signInModels {
	var m signInModels
	if p, err := s.store.layerPart(signInModelsPart(profile, agent, label)); err == nil {
		_ = json.Unmarshal(p.content, &m)
	}
	return m
}

func (s *Server) runModelList(ctx context.Context, w *workerConn, box, cmd string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	stdout := boundedBuffer{limit: 1 << 20}
	stderr := boundedBuffer{limit: 4096}
	if err := s.run(ctx, w, box, api.ExecParams{Argv: []string{"bash", "-o", "pipefail", "-c", cmd}}, &stdout, &stderr); err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return nil, fmt.Errorf("%w: %s", err, msg)
		}
		return nil, err
	}
	return parseModelIDs(stdout.String()), nil
}

// parseModelIDs reads one model ID a line, which a tab and the reasoning
// efforts it takes, comma-separated, may follow; a line with spaces is a
// message, not an ID.
func parseModelIDs(out string) []string {
	ids := []string{}
	for line := range strings.Lines(out) {
		line = strings.TrimSpace(line)
		id, _, _ := strings.Cut(line, "\t")
		if line != "" && !strings.ContainsAny(id, " \t") && !slices.Contains(ids, line) {
			ids = append(ids, line)
		}
	}
	return ids
}

// tagModels are the models of lines, as parseModelIDs reads them, run by agents.
func tagModels(lines, agents []string) []api.Model {
	out := make([]api.Model, 0, len(lines))
	for _, line := range lines {
		id, levels, _ := strings.Cut(line, "\t")
		m := api.Model{ID: id, Agents: agents}
		if levels != "" {
			m.ReasoningEfforts = map[string][]string{}
			for _, a := range agents {
				m.ReasoningEfforts[a] = strings.Split(levels, ",")
			}
		}
		out = append(out, m)
	}
	return out
}

// withEfforts gives models the levels lines name for them.
func withEfforts(models []api.Model, agent string, lines []string) []api.Model {
	named := map[string][]string{}
	for _, m := range tagModels(lines, []string{agent}) {
		named[m.ID] = m.ReasoningEfforts[agent]
	}
	for i, m := range models {
		if levels := named[m.ID]; len(levels) > 0 {
			models[i].ReasoningEfforts = map[string][]string{agent: levels}
		}
	}
	return models
}

func union(a, b []string) []string {
	for _, v := range b {
		if !slices.Contains(a, v) {
			a = append(slices.Clip(a), v)
		}
	}
	return a
}

// dedupModels keeps each ID once, run by every agent any of its entries names,
// with every level its entries name for each.
func dedupModels(ms []api.Model) []api.Model {
	out := []api.Model{}
	at := map[string]int{}
	for _, m := range ms {
		i, ok := at[m.ID]
		if !ok {
			i = len(out)
			at[m.ID] = i
			out = append(out, api.Model{ID: m.ID})
		}
		out[i].Agents = union(out[i].Agents, m.Agents)
		for agent, levels := range m.ReasoningEfforts {
			if out[i].ReasoningEfforts == nil {
				out[i].ReasoningEfforts = map[string][]string{}
			}
			out[i].ReasoningEfforts[agent] = union(out[i].ReasoningEfforts[agent], levels)
		}
	}
	return out
}

func (s *Server) cachedProviderModels(ctx context.Context, src *modelSource) ([]string, error) {
	s.models.mu.Lock()
	c, ok := s.models.m[src.cacheKey]
	s.models.mu.Unlock()
	ttl := modelsTTL
	if c.err != nil {
		ttl = modelsFailTTL
	}
	if ok && time.Since(c.at) < ttl {
		return c.ids, c.err
	}
	// A caller that goes away doesn't leave a failure cached for the next.
	ids, err := s.providerModels(context.WithoutCancel(ctx), src)
	s.models.mu.Lock()
	if s.models.m == nil {
		s.models.m = map[string]cachedModels{}
	}
	s.models.m[src.cacheKey] = cachedModels{at: time.Now(), ids: ids, err: err}
	s.models.mu.Unlock()
	return ids, err
}

// providerModels fetches the model IDs src offers. Its errors name the status,
// never the response, which could repeat what was sent.
func (s *Server) providerModels(ctx context.Context, src *modelSource) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	base := strings.TrimSuffix(src.baseURL, "/")
	var next string
	ids := []string{}
	for range 20 { // pages
		var u string
		q := url.Values{}
		switch src.protocol {
		case "anthropic":
			u = cmp.Or(base, "https://api.anthropic.com") + "/v1/models"
			q.Set("limit", "1000")
			if next != "" {
				q.Set("after_id", next)
			}
		case "openai":
			u = cmp.Or(base, "https://api.openai.com/v1") + "/models"
		case "gemini":
			u = cmp.Or(base, "https://generativelanguage.googleapis.com") + "/v1beta/models"
			q.Set("pageSize", "1000")
			if next != "" {
				q.Set("pageToken", next)
			}
		default:
			return nil, fmt.Errorf("unknown protocol %q", src.protocol)
		}
		if len(q) > 0 {
			u += "?" + q.Encode()
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		switch {
		case src.header != "":
			req.Header.Set(src.header, src.key)
		default:
			req.Header.Set("Authorization", "Bearer "+src.key)
		}
		if src.protocol == "anthropic" {
			req.Header.Set("Anthropic-Version", "2023-06-01")
		}
		resp, err := s.authHTTPClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("%s unreachable", req.URL.Host)
		}
		var page struct {
			Data []struct {
				ID           string `json:"id"`
				Type         string `json:"type"`
				Capabilities struct {
					// Anthropic's: a "supported" flag and one entry a level.
					Effort map[string]json.RawMessage `json:"effort"`
				} `json:"capabilities"`
			} `json:"data"`
			HasMore bool   `json:"has_more"`
			LastID  string `json:"last_id"`
			Models  []struct {
				Name string `json:"name"`
			} `json:"models"`
			NextPageToken string `json:"nextPageToken"`
		}
		err = json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&page)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("%s answered %s", req.URL.Host, resp.Status)
		}
		if err != nil {
			return nil, fmt.Errorf("%s sent a list Hutch can't read", req.URL.Host)
		}
		for _, m := range page.Data {
			// OpenCode Go lists these beside its chat models; no agent runs them.
			if m.Type == "decision" || m.Type == "embedding" {
				continue
			}
			id := m.ID
			if levels := supportedEfforts(m.Capabilities.Effort); len(levels) > 0 {
				id += "\t" + strings.Join(levels, ",")
			}
			ids = append(ids, id)
		}
		for _, m := range page.Models {
			ids = append(ids, strings.TrimPrefix(m.Name, "models/"))
		}
		switch {
		case src.protocol == "anthropic" && page.HasMore && page.LastID != "":
			next = page.LastID
		case src.protocol == "gemini" && page.NextPageToken != "":
			next = page.NextPageToken
		default:
			return ids, nil
		}
	}
	return ids, nil
}

// supportedEfforts is the levels effort marks supported, the usual ones in
// their order and any other after them.
func supportedEfforts(effort map[string]json.RawMessage) []string {
	var levels []string
	for name, raw := range effort {
		var level struct {
			Supported bool `json:"supported"`
		}
		if json.Unmarshal(raw, &level) == nil && level.Supported {
			levels = append(levels, name)
		}
	}
	order := []string{"max", "xhigh", "high", "medium", "low"}
	slices.SortFunc(levels, func(a, b string) int {
		return cmp.Or(cmp.Compare(slices.Index(order, b), slices.Index(order, a)), strings.Compare(a, b))
	})
	return levels
}

// groupModels regroups lists by provider. A list belongs to the provider of its
// key or custom provider, to its agent's only provider, or, for an agent that
// works from several, to the providers its model IDs name (those with none
// stay in the lists). Where several lists reach one provider, the one fetched
// from the provider itself stands for its source.
func groupModels(lists []api.ModelList, set agents.Set) []api.ModelProvider {
	byName := map[string]*api.ModelProvider{}
	var order []string
	rank := map[string]int{"provider": 3, "agent": 2, "catalog": 2, "adapter": 1}
	add := func(name, protocol string, l api.ModelList, ms []api.Model) {
		g, ok := byName[name]
		if !ok {
			bp, builtin := builtinProviderSpecs[name]
			g = &api.ModelProvider{Name: name, Label: bp.Label, Custom: !builtin, Protocol: protocol, Source: l.Source, Note: l.Note}
			byName[name] = g
			order = append(order, name)
		} else if rank[l.Source] > rank[g.Source] {
			g.Source, g.Note = l.Source, l.Note
		}
		g.Models = append(g.Models, ms...)
	}
	for _, l := range lists {
		if l.Kind == "provider" {
			add(strings.TrimPrefix(l.Name, "provider/"), l.Protocol, l, l.Models)
			continue
		}
		a := set[l.Agents[0]]
		if a == nil {
			continue
		}
		if id := providerForKey(a, l.Name); id != "" && l.Kind == "api_key" {
			models := l.Models
			if agentProviderCount(a) > 1 {
				models = slices.DeleteFunc(slices.Clone(models), func(m api.Model) bool {
					prefix, _, ok := strings.Cut(m.ID, "/")
					_, known := builtinProviderSpecs[prefix]
					return ok && known && prefix != id
				})
			}
			add(id, "", l, models)
			continue
		}
		if agentProviderCount(a) == 1 {
			for id := range a.Providers {
				if id == openCodeGo {
					continue
				}
				add(id, "", l, l.Models)
			}
			continue
		}
		split := map[string][]api.Model{}
		for _, m := range l.Models {
			if id, _, ok := strings.Cut(m.ID, "/"); ok {
				if _, known := builtinProviderSpecs[id]; known {
					split[id] = append(split[id], m)
				}
			}
		}
		for _, id := range slices.Sorted(maps.Keys(split)) {
			add(id, "", l, split[id])
		}
	}
	out := make([]api.ModelProvider, 0, len(order))
	for _, name := range order {
		g := byName[name]
		g.Models = dedupModels(g.Models)
		out = append(out, *g)
	}
	slices.SortStableFunc(out, func(a, b api.ModelProvider) int {
		if a.Custom != b.Custom {
			if a.Custom {
				return 1
			}
			return -1
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out
}
