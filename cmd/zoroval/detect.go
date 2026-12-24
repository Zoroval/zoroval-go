package main

import (
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// report is what detect prints. The keys follow the other Zoroval command lines, with clients and
// warnings added.
type report struct {
	Root             string                       `json:"root"`
	Services         []service                    `json:"services"`
	Packages         map[string]map[string]string `json:"packages"`
	Imports          map[string][]string          `json:"imports"`
	LLMCalls         []llmCall                    `json:"llm_calls"`
	Clients          []clientUse                  `json:"clients"`
	Tracing          tracing                      `json:"tracing"`
	EntryPoints      []entryPoint                 `json:"entry_points"`
	ChatIDCandidates []chatID                     `json:"chat_id_candidates"`
	Servers          map[string]serverInfo        `json:"servers"`
	Serverless       []serverless                 `json:"serverless"`
	Env              envInfo                      `json:"env"`
	DeployFiles      []string                     `json:"deploy_files"`
	CIFiles          []string                     `json:"ci_files"`
	CollectorConfigs []string                     `json:"collector_configs"`
	SecretsManagers  []string                     `json:"secrets_managers"`
	Cases            []int                        `json:"cases"`
	ExplainOnly      []int                        `json:"explain_only"`
	Notes            []string                     `json:"notes"`
	Warnings         []warning                    `json:"warnings"`
	Plan             []string                     `json:"plan"`
}

type service struct {
	Path     string `json:"path"`
	Kind     string `json:"kind"`
	Manifest string `json:"manifest"`
}

type otelInfo struct {
	SDK              bool     `json:"sdk"`
	CollectorConfigs []string `json:"collector_configs"`
}

type tracing struct {
	OpenAI        bool      `json:"openai"`
	Anthropic     bool      `json:"anthropic"`
	Gemini        bool      `json:"gemini"`
	Frameworks    []string  `json:"frameworks,omitempty"`
	OTel          *otelInfo `json:"otel,omitempty"`
	Langfuse      bool      `json:"langfuse,omitempty"`
	LangSmith     bool      `json:"langsmith,omitempty"`
	OpenInference []string  `json:"openinference,omitempty"`
	OpenLLMetry   []string  `json:"openllmetry,omitempty"`
	CodeSignals   []signal  `json:"code_signals"`
}

type entryPoint struct {
	File string `json:"file"`
	Line int    `json:"line"`
	Kind string `json:"kind"` // server, script, aws_lambda or google_cloud_function

	model, handles, shutdown bool // reaches a model call, handles stop signals, calls zoroval.Shutdown
}

type serverInfo struct {
	ShutdownHandling bool `json:"shutdown_handling"`
}

type serverless struct {
	Kind string `json:"kind"`
	File string `json:"file"`
}

type envFileInfo struct {
	Path         string   `json:"path"`
	Symlink      bool     `json:"symlink"`
	Tracked      *bool    `json:"tracked"`
	Ignored      *bool    `json:"ignored"`
	Names        []string `json:"names"`
	Inaccessible bool     `json:"inaccessible,omitempty"`
}

type envInfo struct {
	Key          string        `json:"ZOROVAL_INGEST_KEY"`
	EnvFiles     []envFileInfo `json:"env_files"`
	DotenvLoader bool          `json:"dotenv_loader"`
	VendorVars   []string      `json:"vendor_vars"`
	RepoIsGit    bool          `json:"repo_is_git"`
}

type warning struct {
	File    string `json:"file"`
	Line    int    `json:"line"`
	Kind    string `json:"kind"` // no_chat_context or no_shutdown_handling
	Message string `json:"message"`
}

const (
	maxFiles = 20_000
	maxBytes = 1_000_000
)

func set(names ...string) map[string]bool {
	m := map[string]bool{}
	for _, n := range names {
		m[n] = true
	}
	return m
}

var (
	skipDirs = set(".git", "node_modules", "vendor", "testdata", ".venv", "venv", "env", "__pycache__", "dist", "build", ".tox",
		".mypy_cache", ".pytest_cache", "site-packages", ".next", ".idea", ".vscode", ".ruff_cache", ".wrangler", ".vercel")
	deployFiles = set("Dockerfile", "docker-compose.yml", "docker-compose.yaml", "compose.yml", "compose.yaml", "railway.json",
		"railway.toml", "vercel.json", "fly.toml", "render.yaml", "app.yaml", "Procfile", "netlify.toml", "serverless.yml",
		"serverless.yaml", "template.yaml", "samconfig.toml", "cdk.json", "Chart.yaml")
	secretsHints = []string{"secretsmanager", "vault ", "doppler", "1password", "op run", "infisical", "gcloud secrets",
		"azure keyvault", "sops"}
	vendorPrefixes = []string{"LANGFUSE_", "LANGSMITH_", "LANGCHAIN_", "OTEL_EXPORTER_OTLP", "TRACELOOP_", "PHOENIX_", "ARIZE_"}
	collectorFile  = regexp.MustCompile(`^(otel|otelcol|collector)[-_.]?.*\.ya?ml$`)
	oldGo          = regexp.MustCompile(`^1\.(\d|1\d|2[01])(\.|$)`)
)

func hasPrefix(s string, prefixes ...string) bool {
	return slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(s, p) })
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func (a *app) detect(root string, asJSON bool) int {
	if info, err := os.Stat(root); err != nil || !info.IsDir() {
		fmt.Fprintf(a.errOut, "zoroval detect: %s is not a folder\n", root)
		return 2
	}
	r := a.scan(root)
	a.progressDetected(r)
	if asJSON {
		a.printJSON(r)
		return 0
	}
	a.say("Folder: %s", r.Root)
	cases := "Cases: " + joinInts(r.Cases)
	if len(r.ExplainOnly) > 0 {
		cases += "; explain only: " + joinInts(r.ExplainOnly)
	}
	a.say("%s", cases)
	a.say("%s: %s", keyVar, r.Env.Key)
	for _, c := range r.LLMCalls[:min(10, len(r.LLMCalls))] {
		a.say("LLM call: %s:%d %s %s %s", c.File, c.Line, c.Provider, c.Library, c.API)
	}
	for _, c := range r.Clients[:min(10, len(r.Clients))] {
		a.say("Client: %s:%d %s", c.File, c.Line, c.Call)
	}
	for _, c := range r.ChatIDCandidates[:min(10, len(r.ChatIDCandidates))] {
		a.say("Conversation id candidate: %s:%d %s", c.File, c.Line, c.Name)
	}
	for _, note := range r.Notes {
		a.say("Note: %s", note)
	}
	for _, w := range r.Warnings {
		a.say("Warning: %s:%d %s", w.File, w.Line, w.Message)
	}
	a.say("Plan:")
	for _, step := range r.Plan {
		a.say("- %s", step)
	}
	return 0
}

func joinInts(numbers []int) string {
	var parts []string
	for _, n := range numbers {
		parts = append(parts, strconv.Itoa(n))
	}
	return strings.Join(parts, ", ")
}

// moduleAbove finds the go.mod that covers a folder without one of its own.
func moduleAbove(dir string) (goMod, string) {
	for below := "."; ; {
		parent := filepath.Dir(dir)
		if parent == dir {
			return goMod{}, ""
		}
		below = path.Join(filepath.Base(dir), below)
		dir = parent
		if data, err := os.ReadFile(filepath.Join(dir, "go.mod")); err == nil {
			return parseGoMod(string(data)), below
		}
	}
}

func (a *app) scan(root string) *report {
	root, _ = realPath(root)
	r := &report{
		Root: root, Services: []service{}, Packages: map[string]map[string]string{"go": {}}, Imports: map[string][]string{},
		LLMCalls: []llmCall{}, Clients: []clientUse{}, Tracing: tracing{CodeSignals: []signal{}}, EntryPoints: []entryPoint{},
		ChatIDCandidates: []chatID{}, Servers: map[string]serverInfo{}, Serverless: []serverless{}, DeployFiles: []string{},
		CIFiles: []string{}, CollectorConfigs: []string{}, SecretsManagers: []string{}, Cases: []int{}, ExplainOnly: []int{},
		Notes: []string{}, Warnings: []warning{}, Plan: []string{},
	}
	packages := map[string]*goPackage{}
	modules := map[string]string{} // module path to folder
	var envFiles []string
	var hints strings.Builder
	files, unread, old := 0, 0, false

	addModule := func(m goMod, folder string) {
		modules[m.module] = folder
		old = old || oldGo.MatchString(m.goVersion)
		for _, req := range m.requires {
			r.Packages["go"][req.path] = req.version
		}
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		if m, below := moduleAbove(root); below != "" {
			m.module = path.Join(m.module, below)
			addModule(m, ".")
		}
	}
	_ = filepath.WalkDir(root, func(full string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // a folder we may not read
		}
		name := d.Name()
		if d.IsDir() {
			if full != root && skipDirs[name] {
				return filepath.SkipDir
			}
			return nil
		}
		if files++; files > maxFiles {
			r.Notes = append(r.Notes, fmt.Sprintf("Only the first %d files were read. Run detect on the service's own folder.", maxFiles))
			return filepath.SkipAll
		}
		info, err := os.Stat(full)
		if err != nil || !info.Mode().IsRegular() || info.Size() > maxBytes {
			return nil
		}
		rel, _ := filepath.Rel(root, full)
		rel = filepath.ToSlash(rel)
		folder := path.Dir(rel)
		read := func() string {
			data, _ := os.ReadFile(full)
			return string(data)
		}
		addService := func(kind string) {
			if !slices.ContainsFunc(r.Services, func(s service) bool { return s.Path == folder && s.Kind == kind }) {
				r.Services = append(r.Services, service{folder, kind, rel})
			}
		}
		switch {
		case name == "go.mod":
			addModule(parseGoMod(read()), folder)
			addService("go")
		case name == "pyproject.toml" || name == "requirements.txt":
			addService("python")
		case name == "package.json":
			addService("typescript")
		case name == ".env" || strings.HasPrefix(name, ".env.") || strings.HasSuffix(name, ".env"):
			envFiles = append(envFiles, rel)
		case strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go") && !hasPrefix(name, "_", "."):
			if packages[folder] == nil {
				packages[folder] = newPackage(folder)
			}
			if !packages[folder].add(rel, []byte(read())) {
				unread++
			}
		case collectorFile.MatchString(name):
			if text := read(); strings.Contains(text, "receivers") && strings.Contains(text, "exporters") {
				r.CollectorConfigs = append(r.CollectorConfigs, rel)
			}
		}
		if deployFiles[name] || hasPrefix(rel, "k8s/", "kubernetes/", "helm/") {
			r.DeployFiles = append(r.DeployFiles, rel)
			hints.WriteString(read() + "\n")
		}
		if hasPrefix(rel, ".github/workflows/", ".gitlab-ci", ".circleci/") || name == "Jenkinsfile" {
			r.CIFiles = append(r.CIFiles, rel)
			hints.WriteString(read() + "\n")
		}
		return nil
	})
	if unread > 0 {
		r.Notes = append(r.Notes, fmt.Sprintf("%d Go files could not be parsed and were skipped.", unread))
	}
	if old {
		r.Notes = append(r.Notes, "The go.mod file names a Go version below 1.22. The Zoroval SDK needs Go 1.22 or newer.")
	}

	a.readCode(r, packages, modules)
	a.readEnv(r, envFiles)
	lowered := strings.ToLower(hints.String())
	for _, hint := range secretsHints {
		if strings.Contains(lowered, hint) {
			r.SecretsManagers = append(r.SecretsManagers, strings.TrimSpace(hint))
		}
	}
	for _, rel := range r.DeployFiles {
		switch name := path.Base(rel); {
		case hasPrefix(name, "serverless.", "template.yaml", "samconfig"):
			r.Serverless = append(r.Serverless, serverless{"serverless_config", rel})
		case name == "vercel.json" && slices.ContainsFunc(sortedKeys(packages), func(dir string) bool {
			return packages[dir].exported && (dir == "api" || strings.HasPrefix(dir, "api/") || strings.Contains(dir, "/api"))
		}):
			r.Serverless = append(r.Serverless, serverless{"vercel_go", rel})
		}
	}
	r.classify()
	r.plan()
	return r
}

func (a *app) readCode(r *report, packages map[string]*goPackage, modules map[string]string) {
	dirs := sortedKeys(packages)
	imports := map[string]map[string]bool{}
	for _, dir := range dirs {
		p := packages[dir]
		p.scan()
		for _, f := range p.files {
			for _, importPath := range f.imports {
				first, _, _ := strings.Cut(importPath, "/")
				if !strings.Contains(first, ".") || localDir(importPath, modules) != "-" {
					continue
				}
				if imports[importPath] == nil {
					imports[importPath] = map[string]bool{}
				}
				imports[importPath][f.rel] = true
			}
		}
		sort.SliceStable(p.calls, func(i, j int) bool {
			return p.calls[i].File < p.calls[j].File || p.calls[i].File == p.calls[j].File && p.calls[i].Line < p.calls[j].Line
		})
		r.LLMCalls = append(r.LLMCalls, p.calls...)
		r.Clients = append(r.Clients, p.clients...)
		r.ChatIDCandidates = append(r.ChatIDCandidates, p.chatIDs...)
		r.Tracing.CodeSignals = append(r.Tracing.CodeSignals, p.signals...)
		if p.lambda != nil {
			r.Serverless = append(r.Serverless, serverless{p.lambda.Signal, p.lambda.File})
		}
	}
	for importPath, files := range imports {
		r.Imports[importPath] = sortedKeys(files)
	}

	handled := map[string]bool{} // by kind of server: every program that starts one handles stop signals
	for _, dir := range dirs {
		p := packages[dir]
		for kind := range p.servers {
			r.Servers[kind] = serverInfo{}
		}
		if p.main == nil {
			continue
		}
		entry := entryPoint{File: p.main.File, Line: p.main.Line, Kind: "script"}
		var first *signal
		kinds := map[string]bool{}
		for _, q := range reachable(p, packages, modules) {
			entry.model = entry.model || len(q.calls) > 0
			entry.handles = entry.handles || q.handles
			entry.shutdown = entry.shutdown || q.has("zoroval_shutdown")
			for _, kind := range sortedKeys(q.servers) {
				s := q.servers[kind]
				kinds[kind] = true
				if first == nil {
					first = &s
				}
			}
			if q.lambda != nil {
				entry.Kind = q.lambda.Signal
			}
		}
		if entry.Kind == "script" && first != nil {
			entry.Kind = "server"
		}
		for kind := range kinds {
			before, known := handled[kind]
			handled[kind] = entry.handles && (before || !known)
		}
		if entry.Kind == "server" && !entry.handles {
			r.Warnings = append(r.Warnings, warning{first.File, first.Line, "no_shutdown_handling",
				fmt.Sprintf("the server started by %s has no shutdown handling, so the last traces are lost when it stops. %s", entry.File, shutdownAdvice)})
		}
		r.EntryPoints = append(r.EntryPoints, entry)
	}
	for kind, ok := range handled {
		r.Servers[kind] = serverInfo{ok}
	}
	for _, c := range r.LLMCalls {
		if c.bare {
			fix := "For user chat calls, pass the chat ctx; for non-chat jobs, wrap with zoroval.StartTrace(ctx, name); for internal background helpers (title generators, intent routers, topic workers), use zoroval.Ignore(ctx) or an untraced client."
			if strings.HasPrefix(c.reason, "http.") {
				fix = "Use http.NewRequestWithContext: for user chat calls, pass the chat ctx; for non-chat jobs, wrap with zoroval.StartTrace(ctx, name); for internal background helpers (title generators, intent routers, topic workers), use zoroval.Ignore(ctx) or an untraced client."
			}
			r.Warnings = append(r.Warnings, warning{c.File, c.Line, "no_chat_context",
				fmt.Sprintf("the model call uses %s, so it does not join a chat. %s", c.reason, fix)})
		}
	}
	// Entry points that reach a model call come first: the plan starts there.
	sort.SliceStable(r.EntryPoints, func(i, j int) bool { return r.EntryPoints[i].model && !r.EntryPoints[j].model })
}

// readEnv lists env files and the names in them, never a value.
func (a *app) readEnv(r *report, envFiles []string) {
	r.Env = envInfo{Key: "absent", EnvFiles: []envFileInfo{}, VendorVars: []string{}, RepoIsGit: gitRoot(r.Root) != ""}
	names := map[string]bool{}
	for _, entry := range a.environ() {
		name, _, _ := strings.Cut(entry, "=")
		names[name] = true
	}
	for _, rel := range envFiles {
		full := filepath.Join(r.Root, filepath.FromSlash(rel))
		link, _ := os.Lstat(full)
		info := envFileInfo{Path: rel, Symlink: link != nil && link.Mode()&fs.ModeSymlink != 0}
		if repo := gitRoot(filepath.Dir(full)); repo != "" {
			tracked, ignored := isTracked(full, repo), isIgnored(full, repo)
			info.Tracked, info.Ignored = &tracked, &ignored
		}
		found, err := envNames(full)
		info.Names, info.Inaccessible = found, err != nil
		for _, name := range found {
			names[name] = true
		}
		switch {
		case err != nil && r.Env.Key == "absent":
			r.Env.Key = "inaccessible"
		case slices.Contains(found, keyVar) && !strings.HasPrefix(r.Env.Key, "present"):
			r.Env.Key = "present in " + rel
		}
		r.Env.EnvFiles = append(r.Env.EnvFiles, info)
	}
	if a.getenv(keyVar) != "" {
		r.Env.Key = "present"
	}
	for _, name := range sortedKeys(names) {
		if hasPrefix(name, vendorPrefixes...) {
			r.Env.VendorVars = append(r.Env.VendorVars, name)
		}
	}
	for importPath := range r.Imports {
		r.Env.DotenvLoader = r.Env.DotenvLoader || dotenvLoaders[importPath]
	}
}

func (r *report) signaled(name string) bool {
	return slices.ContainsFunc(r.Tracing.CodeSignals, func(s signal) bool { return s.Signal == name })
}

func (r *report) vendorVar(prefixes ...string) bool {
	return slices.ContainsFunc(r.Env.VendorVars, func(n string) bool { return hasPrefix(n, prefixes...) })
}

// classify maps the report to the numbered cases of the setup guide.
func (r *report) classify() {
	t := &r.Tracing
	paths := map[string]bool{}
	for p := range r.Packages["go"] {
		paths[p] = true
	}
	for p := range r.Imports {
		paths[p] = true
	}
	providers := map[string]bool{}
	for _, c := range r.LLMCalls {
		providers[c.Provider] = true
	}
	otelSDK := false
	for _, p := range sortedKeys(paths) {
		providers[providerOf(libraryOf(p))] = true
		otelSDK = otelSDK || hasPrefix(p, "go.opentelemetry.io/otel/sdk")
		t.Langfuse = t.Langfuse || otherTracing["langfuse"].MatchString(p)
		t.LangSmith = t.LangSmith || otherTracing["langsmith"].MatchString(p)
		if otherTracing["openinference"].MatchString(p) {
			t.OpenInference = append(t.OpenInference, p)
		}
		if otherTracing["openllmetry"].MatchString(p) {
			t.OpenLLMetry = append(t.OpenLLMetry, p)
		}
		for _, f := range frameworks {
			if hasPrefix(p, f) && !slices.Contains(t.Frameworks, f) {
				t.Frameworks = append(t.Frameworks, f)
			}
		}
	}
	t.OpenAI, t.Anthropic, t.Gemini = providers["openai"], providers["anthropic"], providers["gemini"]
	t.LangSmith = t.LangSmith || r.vendorVar("LANGSMITH_", "LANGCHAIN_TRACING")
	if otelSDK || r.signaled("otel_provider") || r.signaled("otel_set_provider") || len(r.CollectorConfigs) > 0 || r.vendorVar("OTEL_EXPORTER_OTLP") {
		t.OTel = &otelInfo{otelSDK, r.CollectorConfigs}
	}

	model := t.OpenAI || t.Anthropic || t.Gemini
	other := t.OTel != nil || len(t.OpenInference) > 0 || len(t.OpenLLMetry) > 0
	for _, c := range []struct {
		number int
		found  bool
	}{
		{1, model && !other},
		{3, t.OTel != nil},
		{4, len(t.OpenInference) > 0 || len(t.OpenLLMetry) > 0},
		{7, len(r.Serverless) > 0 || len(r.Servers) > 0},
		{9, true},
	} {
		if c.found {
			r.Cases = append(r.Cases, c.number)
		}
	}
	if t.LangSmith {
		r.ExplainOnly = append(r.ExplainOnly, 5)
	}
	if len(r.Services) > 1 {
		r.ExplainOnly = append(r.ExplainOnly, 8)
	}

	if other || t.Langfuse || t.LangSmith {
		r.Notes = append(r.Notes, "Other tracing found. Leave it as it is: the Zoroval Go SDK sends its own traces and does not use or change it.")
	}
	if len(t.Frameworks) > 0 {
		r.Notes = append(r.Notes, fmt.Sprintf("Frameworks found (%s): their model calls are traced when the framework accepts an http.Client that uses %s.",
			strings.Join(t.Frameworks, ", "), apiTransport))
	}
	if !model && len(t.Frameworks) == 0 {
		r.Notes = append(r.Notes, "No OpenAI, Anthropic or Gemini client found in Go code. Other providers need OTel GenAI instrumentation.")
	}
	for _, s := range r.Services {
		if s.Kind != "go" {
			r.Notes = append(r.Notes, "This repo has services in other languages. Set up each one that calls a model with the Zoroval SDK of its language.")
			break
		}
	}
	spellings := map[string]string{}
	for _, c := range r.ChatIDCandidates {
		if plain := plainName(c.Name); spellings[plain] == "" {
			spellings[plain] = c.Name
		}
	}
	switch {
	case len(spellings) > 1:
		var names []string
		for _, plain := range sortedKeys(spellings) {
			names = append(names, spellings[plain])
		}
		r.Notes = append(r.Notes, fmt.Sprintf("Several possible conversation ids (%s): ask the user which one.", strings.Join(names, ", ")))
	case len(spellings) == 0 && model:
		r.Notes = append(r.Notes, "No conversation id found. Ask whether this is a chat app and where its chat id lives.")
	}
}
