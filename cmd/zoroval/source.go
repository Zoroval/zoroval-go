package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// The source is read file by file without type information, so it works on code that does not build. Names
// are followed through the imports of the file and assignments in the same function or package.

type llmCall struct {
	File     string `json:"file"`
	Line     int    `json:"line"`
	Provider string `json:"provider"`
	Library  string `json:"library"`
	API      string `json:"api"`

	fn     string
	bare   bool // no usable context: context.Background(), context.TODO() or none
	reason string
}

type clientUse struct {
	File     string `json:"file"`
	Line     int    `json:"line"`
	Provider string `json:"provider"`
	Library  string `json:"library"`
	Call     string `json:"call"`
	Traced   bool   `json:"traced"` // already set up with zoroval
}

type chatID struct {
	File string `json:"file"`
	Line int    `json:"line"`
	Name string `json:"name"`

	fn   string
	expr string // how the code can refer to it; empty when it is only a key or a field
}

type signal struct {
	File   string `json:"file"`
	Line   int    `json:"line"`
	Signal string `json:"signal"`
}

type goFile struct {
	rel     string
	ast     *ast.File
	imports map[string]string // name in this file to import path
}

// goPackage is one folder of Go files.
type goPackage struct {
	dir       string
	fset      *token.FileSet
	files     []*goFile
	libraries map[string]bool
	globals   map[string]ast.Expr   // package variables and constants
	fields    map[string][]ast.Expr // values given to struct fields
	chats     map[string]bool       // variables and fields that hold a Gemini chat
	claude    bool                  // the package mentions Anthropic
	seen      map[token.Pos]bool    // texts already read as the address of a call

	calls    []llmCall
	clients  []clientUse
	chatIDs  []chatID
	signals  []signal
	servers  map[string]signal // first use of each kind
	lambda   *signal
	handles  bool // reacts to a stop signal
	main     *signal
	exported bool // has func Handler(w, r), as serverless hosts expect
}

func (p *goPackage) has(name string) bool {
	return slices.ContainsFunc(p.signals, func(s signal) bool { return s.Signal == name })
}

func (p *goPackage) add(rel string, src []byte) bool {
	file, err := parser.ParseFile(p.fset, rel, src, parser.SkipObjectResolution)
	if file == nil || err != nil && len(file.Decls) == 0 {
		return false
	}
	f := &goFile{rel: rel, ast: file, imports: map[string]string{}}
	for _, spec := range file.Imports {
		importPath, _ := strconv.Unquote(spec.Path.Value)
		name := defaultName(importPath)
		if spec.Name != nil {
			name = spec.Name.Name
		}
		if name == "_" || name == "." {
			name += importPath // keep it in the list; code cannot name it
		}
		f.imports[name] = importPath
		if library := libraryOf(importPath); library != "" {
			p.libraries[library] = true
		}
	}
	p.files = append(p.files, f)
	return true
}

func newPackage(dir string) *goPackage {
	return &goPackage{
		dir: dir, fset: token.NewFileSet(), libraries: map[string]bool{}, globals: map[string]ast.Expr{},
		fields: map[string][]ast.Expr{}, chats: map[string]bool{}, seen: map[token.Pos]bool{}, servers: map[string]signal{},
	}
}

func (p *goPackage) line(n ast.Node) int { return p.fset.Position(n.Pos()).Line }

// walk visits every node with the nodes around it, outermost first.
func walk(root ast.Node, visit func(n ast.Node, around []ast.Node)) {
	var around []ast.Node
	ast.Inspect(root, func(n ast.Node) bool {
		if n == nil {
			around = around[:len(around)-1]
			return true
		}
		visit(n, around)
		around = append(around, n)
		return true
	})
}

func (p *goPackage) scan() {
	for _, f := range p.files {
		p.collect(f)
	}
	for _, f := range p.files {
		walk(f.ast, func(n ast.Node, around []ast.Node) { p.visit(f, n, around) })
	}
	for _, f := range p.files {
		p.looseAddresses(f)
	}
}

// collect notes what the names in a package stand for.
func (p *goPackage) collect(f *goFile) {
	for _, decl := range f.ast.Decls {
		switch d := decl.(type) {
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				if v, ok := spec.(*ast.ValueSpec); ok {
					for i, name := range v.Names {
						if i < len(v.Values) {
							p.globals[name.Name] = v.Values[i]
						}
					}
				}
			}
		case *ast.FuncDecl:
			if d.Recv == nil && d.Name.Name == "main" && f.ast.Name.Name == "main" {
				p.main = &signal{File: f.rel, Line: p.line(d)}
			}
			if d.Recv == nil && ast.IsExported(d.Name.Name) && d.Type.Params.NumFields() == 2 && len(d.Type.Params.List) == 2 &&
				types.ExprString(d.Type.Params.List[0].Type) == "http.ResponseWriter" {
				p.exported = true
			}
		}
	}
	isChat := func(t ast.Expr) bool {
		if star, ok := t.(*ast.StarExpr); ok {
			t = star.X
		}
		importPath, name := f.selector(t)
		return name == "Chat" && libraryOf(importPath) == googleGenAI
	}
	ast.Inspect(f.ast, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.BasicLit:
			p.claude = p.claude || strings.Contains(strings.ToLower(n.Value), "anthropic")
		case *ast.KeyValueExpr:
			if key, ok := n.Key.(*ast.Ident); ok {
				p.fields[key.Name] = append(p.fields[key.Name], n.Value)
			}
		case *ast.Field:
			if isChat(n.Type) {
				for _, name := range n.Names {
					p.chats[name.Name] = true
				}
			}
		case *ast.AssignStmt:
			for i, left := range n.Lhs {
				right := n.Rhs[min(i, len(n.Rhs)-1)]
				if sel, ok := left.(*ast.SelectorExpr); ok {
					p.fields[sel.Sel.Name] = append(p.fields[sel.Sel.Name], right)
				}
				if call, ok := right.(*ast.CallExpr); ok && i == 0 && strings.HasSuffix(dotted(call.Fun), ".Chats.Create") {
					p.chats[lastName(left)] = true
				}
			}
		}
		return true
	})
}

// selector resolves pkg.Name to the import path of pkg.
func (f *goFile) selector(e ast.Expr) (importPath, name string) {
	if sel, ok := e.(*ast.SelectorExpr); ok {
		if x, ok := sel.X.(*ast.Ident); ok {
			return f.imports[x.Name], sel.Sel.Name
		}
	}
	return "", ""
}

func dotted(e ast.Expr) string {
	switch e := e.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		return dotted(e.X) + "." + e.Sel.Name
	case *ast.CallExpr:
		return dotted(e.Fun) + "()"
	case *ast.ParenExpr:
		return dotted(e.X)
	case *ast.IndexExpr:
		return dotted(e.X) + "[]"
	}
	return ""
}

func lastName(e ast.Expr) string {
	name := dotted(e)
	return name[strings.LastIndex(name, ".")+1:]
}

// functions returns the functions around a node, innermost first.
func functions(around []ast.Node) []ast.Node {
	var fns []ast.Node
	for i := len(around) - 1; i >= 0; i-- {
		switch around[i].(type) {
		case *ast.FuncDecl, *ast.FuncLit:
			fns = append(fns, around[i])
		}
	}
	return fns
}

// functionID names the outermost function around a node.
func (p *goPackage) functionID(f *goFile, around []ast.Node) string {
	fns := functions(around)
	if len(fns) == 0 {
		return ""
	}
	return f.rel + ":" + strconv.Itoa(p.line(fns[len(fns)-1]))
}

func (p *goPackage) visit(f *goFile, n ast.Node, around []ast.Node) {
	switch n := n.(type) {
	case *ast.CallExpr:
		p.visitCall(f, n, around)
	case *ast.CompositeLit:
		if importPath, name := f.selector(n.Type); importPath == "net/http" && name == "Server" {
			p.server("net-http", f, n)
		}
	case *ast.Field:
		for _, name := range n.Names {
			expr := name.Name
			if typ, ok := n.Type.(*ast.Ident); ok && (strings.HasPrefix(typ.Name, "int") || strings.HasPrefix(typ.Name, "uint")) {
				expr = "fmt.Sprint(" + expr + ")"
			}
			if len(functions(around)) == 0 {
				expr = "" // a field of a type
			}
			p.chatID(f, name, name.Name, expr, around)
		}
	case *ast.SelectorExpr:
		if f.imports[dotted(n.X)] != "" {
			return // a name in another package
		}
		expr := types.ExprString(n)
		if call, ok := around[len(around)-1].(*ast.CallExpr); ok && call.Fun == n {
			if expr += "()"; len(call.Args) > 0 {
				expr = ""
			}
		}
		p.chatID(f, n, n.Sel.Name, expr, around)
	case *ast.AssignStmt:
		if n.Tok == token.DEFINE {
			for _, left := range n.Lhs {
				p.chatID(f, left, lastName(left), lastName(left), around)
			}
		}
	case *ast.BasicLit:
		if n.Kind != token.STRING || len(around) == 0 {
			return
		}
		switch around[len(around)-1].(type) {
		case *ast.CallExpr, *ast.IndexExpr:
			name, _ := strconv.Unquote(n.Value)
			p.chatID(f, n, name, "", around)
		}
	}
}

var chatIDNames = map[string]bool{
	"conversationid": true, "sessionid": true, "chatid": true, "threadid": true, "dialogid": true, "roomid": true,
}

// plainName makes ChatID, chat_id and X-Chat-Id the same.
func plainName(name string) string {
	plain := strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, name)
	if strings.HasPrefix(name, "X-") || strings.HasPrefix(name, "x-") {
		plain = plain[1:]
	}
	return plain
}

func (p *goPackage) chatID(f *goFile, n ast.Node, name, expr string, around []ast.Node) {
	if len(name) > 40 || !chatIDNames[plainName(name)] {
		return
	}
	id := chatID{File: f.rel, Line: p.line(n), Name: name, fn: p.functionID(f, around), expr: expr}
	if strings.Contains(expr, "\n") || len(expr) > 80 {
		id.expr = ""
	}
	for i, other := range p.chatIDs {
		if other.File == id.File && other.Line == id.Line && plainName(other.Name) == plainName(name) {
			if other.expr == "" {
				p.chatIDs[i] = id
			}
			return
		}
	}
	p.chatIDs = append(p.chatIDs, id)
}

func (p *goPackage) signal(f *goFile, n ast.Node, name string) {
	p.signals = append(p.signals, signal{f.rel, p.line(n), name})
}

func (p *goPackage) server(kind string, f *goFile, n ast.Node) {
	if _, ok := p.servers[kind]; !ok {
		p.servers[kind] = signal{File: f.rel, Line: p.line(n), Signal: kind}
	}
}

func (p *goPackage) visitCall(f *goFile, n *ast.CallExpr, around []ast.Node) {
	importPath, name := f.selector(n.Fun)
	if name == "" {
		name = lastName(n.Fun)
	}
	switch {
	case importPath == sdkModule:
		p.signal(f, n, "zoroval_"+strings.ToLower(name))
	case importPath == "os/signal" && strings.HasPrefix(name, "Notify"),
		strings.HasSuffix(name, "SignalHandler"), strings.HasSuffix(name, "SignalContext"),
		importPath == "go.uber.org/fx" && name == "New":
		p.handles = true
	case importPath == "go.opentelemetry.io/otel" && name == "SetTracerProvider":
		p.signal(f, n, "otel_set_provider")
	case importPath == "go.opentelemetry.io/otel/sdk/trace" && name == "NewTracerProvider":
		p.signal(f, n, "otel_provider")
	case dotenvLoaders[importPath]:
		p.signal(f, n, "dotenv")
	case strings.HasPrefix(importPath, "github.com/aws/aws-lambda-go/lambda") && strings.HasPrefix(name, "Start"),
		strings.HasPrefix(importPath, "github.com/GoogleCloudPlatform/functions-framework-go"):
		if p.lambda == nil {
			p.lambda = &signal{f.rel, p.line(n), "aws_lambda"}
			if !strings.Contains(importPath, "aws") {
				p.lambda.Signal = "google_cloud_function"
			}
		}
	case serverOf(importPath, name) != "":
		p.server(serverOf(importPath, name), f, n)
	case importPath == "" && (name == "ListenAndServe" || name == "ListenAndServeTLS"):
		p.server("net-http", f, n)
	}

	if library := libraryOf(importPath); library != "" && isRoot(importPath, library) && clientSetup[library][name] {
		p.clients = append(p.clients, clientUse{
			File: f.rel, Line: p.line(n), Provider: providerOf(library), Library: library,
			Call: dotted(n.Fun), Traced: f.traced(n, around),
		})
	}
	if library, api := p.modelCall(f, n, around); library != "" {
		call := llmCall{File: f.rel, Line: p.line(n), Provider: providerOf(library), Library: library, API: api, fn: p.functionID(f, around)}
		if len(n.Args) > 0 {
			call.reason, call.bare = p.bareContext(n.Args[0], n.Pos(), functions(around), 8)
		}
		p.calls = append(p.calls, call)
		return
	}
	p.httpCall(f, n, importPath, name, around)
}

// traced reports whether the function that makes a client also uses the zoroval middleware or transport.
func (f *goFile) traced(call *ast.CallExpr, around []ast.Node) bool {
	var where ast.Node = call
	if fns := functions(around); len(fns) > 0 {
		where = fns[len(fns)-1]
	} else if len(around) > 0 {
		where = around[len(around)-1]
	}
	found := false
	ast.Inspect(where, func(n ast.Node) bool {
		if e, ok := n.(ast.Expr); ok {
			importPath, name := f.selector(e)
			found = found || importPath == sdkModule && (name == "Middleware" || name == "Transport")
		}
		return !found
	})
	return found
}

func (p *goPackage) modelCall(f *goFile, n *ast.CallExpr, around []ast.Node) (library, api string) {
	full := dotted(n.Fun)
	for _, l := range libraries {
		if !p.libraries[l.name] {
			continue
		}
		for _, end := range modelCalls[l.name] {
			if strings.HasSuffix(full, "."+end) && !strings.Contains(full, "Threads.") {
				if strings.HasSuffix(full, ".Beta."+end) {
					end = "Beta." + end
				}
				return l.name, end
			}
		}
	}
	name := lastName(n.Fun)
	if sel, ok := n.Fun.(*ast.SelectorExpr); ok && p.libraries[googleGenAI] && genAIChatCalls[name] && p.chats[lastName(sel.X)] {
		return googleGenAI, "Chat." + name
	}
	if name != "New" && name != "NewStreaming" {
		return "", ""
	}
	for _, arg := range n.Args {
		if id, ok := arg.(*ast.Ident); ok {
			if value, _, found := assigned(id.Name, n.Pos(), functions(around)); found && value != nil {
				arg = value
			}
		}
		if lit, ok := arg.(*ast.CompositeLit); ok {
			importPath, typ := f.selector(lit.Type)
			if library := libraryOf(importPath); library != "" && modelParams[typ] != "" {
				return library, modelParams[typ] + name
			}
		}
	}
	return "", ""
}

// assigned finds the value that a name has at a position: the last assignment before it whose block is
// still open there. found is also true for a parameter, with a nil value.
func assigned(name string, at token.Pos, fns []ast.Node) (value ast.Expr, pos token.Pos, found bool) {
	for _, fn := range fns {
		walk(fn, func(n ast.Node, around []ast.Node) {
			if n.Pos() >= at || len(around) == 0 {
				return
			}
			set := func(i int, values []ast.Expr) {
				if len(values) > 0 && n.End() <= at && blockEnd(around) >= at {
					value, pos, found = values[min(i, len(values)-1)], n.Pos(), true
				}
			}
			switch n := n.(type) {
			case *ast.AssignStmt:
				for i, left := range n.Lhs {
					if id, ok := left.(*ast.Ident); ok && id.Name == name {
						set(i, n.Rhs)
					}
				}
			case *ast.ValueSpec:
				for i, id := range n.Names {
					if id.Name == name {
						set(i, n.Values)
					}
				}
			}
		})
		if found {
			return value, pos, true
		}
		var typ *ast.FuncType
		switch fn := fn.(type) {
		case *ast.FuncDecl:
			typ = fn.Type
		case *ast.FuncLit:
			typ = fn.Type
		}
		for _, field := range typ.Params.List {
			for _, id := range field.Names {
				if id.Name == name {
					return nil, token.NoPos, true
				}
			}
		}
	}
	return nil, token.NoPos, false
}

func blockEnd(around []ast.Node) token.Pos {
	for i := len(around) - 1; i >= 0; i-- {
		switch n := around[i].(type) {
		case *ast.BlockStmt, *ast.CaseClause, *ast.CommClause, *ast.IfStmt, *ast.ForStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt:
			return n.End()
		}
	}
	return token.NoPos
}

// bareContext reports whether a context starts at context.Background() or context.TODO().
func (p *goPackage) bareContext(e ast.Expr, at token.Pos, fns []ast.Node, depth int) (string, bool) {
	if depth == 0 {
		return "", false
	}
	switch e := e.(type) {
	case *ast.CallExpr:
		name := dotted(e.Fun)
		if name == "context.Background" || name == "context.TODO" {
			return name + "()", true
		}
		if strings.HasPrefix(name, "context.With") && len(e.Args) > 0 {
			return p.bareContext(e.Args[0], at, fns, depth-1)
		}
	case *ast.Ident:
		value, pos, found := assigned(e.Name, at, fns)
		if !found {
			value, pos, fns = p.globals[e.Name], token.NoPos, nil
		}
		if value != nil {
			return p.bareContext(value, pos, fns, depth-1)
		}
	}
	return "", false
}

// httpCall finds plain HTTP requests to the model APIs.
func (p *goPackage) httpCall(f *goFile, n *ast.CallExpr, importPath, name string, around []ast.Node) {
	usesHTTP := false
	for _, imported := range f.imports {
		usesHTTP = usesHTTP || imported == "net/http"
	}
	if !usesHTTP {
		return
	}
	var address, method, ctx ast.Expr
	switch {
	case importPath == "net/http" && name == "NewRequest" && len(n.Args) == 3:
		method, address = n.Args[0], n.Args[1]
	case importPath == "net/http" && name == "NewRequestWithContext" && len(n.Args) == 4:
		ctx, method, address = n.Args[0], n.Args[1], n.Args[2]
	case name == "Post" && len(n.Args) == 3:
		address = n.Args[0]
	default:
		return
	}
	if method != nil && (strings.HasSuffix(dotted(method), "MethodGet") || strings.Contains(types.ExprString(method), `"GET"`)) {
		return
	}
	fns := functions(around)
	var texts []*ast.BasicLit
	p.texts(address, n.Pos(), fns, 5, &texts)
	provider, api := p.endpoint(texts)
	if provider == "" {
		return
	}
	for _, t := range texts {
		p.seen[t.Pos()] = true
	}
	call := llmCall{File: f.rel, Line: p.line(n), Provider: provider, Library: "net/http", API: api, fn: p.functionID(f, around)}
	switch {
	case ctx != nil:
		call.reason, call.bare = p.bareContext(ctx, n.Pos(), fns, 8)
	case len(fns) == 0 || !givesContext(fns[0]):
		call.reason, call.bare = "http."+name, true
	}
	p.calls = append(p.calls, call)
}

// givesContext reports whether a function sets the context of a request after making it.
func givesContext(fn ast.Node) bool {
	found := false
	ast.Inspect(fn, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok && len(call.Args) == 1 {
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok && (sel.Sel.Name == "WithContext" || sel.Sel.Name == "Clone") {
				found = true
			}
		}
		return !found
	})
	return found
}

// texts collects the string constants that an expression is built from.
func (p *goPackage) texts(e ast.Expr, at token.Pos, fns []ast.Node, depth int, out *[]*ast.BasicLit) {
	if depth == 0 || e == nil {
		return
	}
	switch e := e.(type) {
	case *ast.BasicLit:
		if e.Kind == token.STRING {
			*out = append(*out, e)
		}
	case *ast.BinaryExpr:
		p.texts(e.X, at, fns, depth, out)
		p.texts(e.Y, at, fns, depth, out)
	case *ast.ParenExpr:
		p.texts(e.X, at, fns, depth, out)
	case *ast.CallExpr:
		if sel, ok := e.Fun.(*ast.SelectorExpr); ok {
			if _, isIdent := sel.X.(*ast.Ident); !isIdent { // u.JoinPath(...).String()
				p.texts(sel.X, at, fns, depth-1, out)
			}
		}
		for _, arg := range e.Args {
			p.texts(arg, at, fns, depth-1, out)
		}
	case *ast.SelectorExpr:
		for _, value := range p.fields[e.Sel.Name] {
			if _, ok := value.(*ast.BasicLit); ok || depth > 3 {
				p.texts(value, token.NoPos, nil, depth-1, out)
			}
		}
	case *ast.Ident:
		if value, pos, found := assigned(e.Name, at, fns); found {
			p.texts(value, pos, fns, depth-1, out)
		} else if value := p.globals[e.Name]; value != nil {
			p.texts(value, token.NoPos, nil, depth-1, out)
		}
	}
}

var (
	chatPath      = regexp.MustCompile(`/chat/completions/?(\?|$)`)
	responsesPath = regexp.MustCompile(`/responses/?(\?|$)`)
	messagesPath  = regexp.MustCompile(`/v1/messages/?(\?|$)`)
	geminiPath    = regexp.MustCompile(`:(generateContent|streamGenerateContent)\b`)
)

// endpoint says which model API an address belongs to.
func (p *goPackage) endpoint(texts []*ast.BasicLit) (provider, api string) {
	var parts []string
	for _, t := range texts {
		s, _ := strconv.Unquote(t.Value)
		parts = append(parts, s)
	}
	matches := func(re *regexp.Regexp) bool { return slices.ContainsFunc(parts, re.MatchString) }
	all := strings.ToLower(strings.Join(parts, " "))
	switch {
	case matches(geminiPath):
		return "gemini", "generateContent"
	case matches(chatPath):
		return "openai", "chat/completions"
	case matches(responsesPath) && strings.Contains(all, "openai"):
		return "openai", "responses"
	case matches(messagesPath) && (strings.Contains(all, "anthropic") || p.claude && !strings.Contains(all, "://")):
		return "anthropic", "messages"
	}
	return "", ""
}

// looseAddresses reports full addresses of model APIs that no request in the package was seen to use, for
// example one passed to a helper.
func (p *goPackage) looseAddresses(f *goFile) {
	walk(f.ast, func(n ast.Node, around []ast.Node) {
		lit, ok := n.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING || p.seen[lit.Pos()] || !strings.Contains(lit.Value, "://") {
			return
		}
		if provider, api := p.endpoint([]*ast.BasicLit{lit}); provider != "" {
			p.calls = append(p.calls, llmCall{File: f.rel, Line: p.line(lit), Provider: provider, Library: "net/http", API: api, fn: p.functionID(f, around)})
		}
	})
}

// reachable returns the packages of this repo that a package imports, directly or not, and itself.
func reachable(start *goPackage, packages map[string]*goPackage, modules map[string]string) []*goPackage {
	seen := map[*goPackage]bool{start: true}
	list := []*goPackage{start}
	for i := 0; i < len(list); i++ {
		for _, f := range list[i].files {
			for _, importPath := range f.imports {
				if next := packages[localDir(importPath, modules)]; next != nil && !seen[next] {
					seen[next] = true
					list = append(list, next)
				}
			}
		}
	}
	return list
}

// localDir is the folder of an import path in this repo, or "-". modules maps module paths to folders.
func localDir(importPath string, modules map[string]string) string {
	best, dir := "", "-"
	for module, folder := range modules {
		if module != "" && len(module) > len(best) && (importPath == module || strings.HasPrefix(importPath, module+"/")) {
			best, dir = module, path.Join(folder, strings.TrimPrefix(importPath, module))
		}
	}
	return dir
}
