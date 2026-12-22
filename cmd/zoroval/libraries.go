package main

import (
	"path"
	"regexp"
	"strings"
)

const sdkModule = "github.com/zoroval/zoroval-go"

const (
	openAIOfficial    = "openai-go"
	anthropicOfficial = "anthropic-sdk-go"
	openAICommunity   = "go-openai"
	googleGenAI       = "genai"
)

// The client libraries whose calls can be traced. A path can have a major version and a subpackage.
var libraries = []struct {
	name, provider string
	root           *regexp.Regexp
}{
	{openAIOfficial, "openai", regexp.MustCompile(`^github\.com/openai/openai-go(/v\d+)?(/|$)`)},
	{anthropicOfficial, "anthropic", regexp.MustCompile(`^github\.com/anthropics/anthropic-sdk-go(/v\d+)?(/|$)`)},
	{openAICommunity, "openai", regexp.MustCompile(`^github\.com/sashabaranov/go-openai(/|$)`)},
	{googleGenAI, "gemini", regexp.MustCompile(`^google\.golang\.org/genai(/|$)`)},
}

// libraryOf names the client library that an import path belongs to, or "".
func libraryOf(importPath string) string {
	for _, l := range libraries {
		if l.root.MatchString(importPath) {
			return l.name
		}
	}
	return ""
}

func providerOf(library string) string {
	for _, l := range libraries {
		if l.name == library {
			return l.provider
		}
	}
	return ""
}

// Constructors in the main package of each library.
var clientSetup = map[string]map[string]bool{
	openAIOfficial:    {"NewClient": true},
	anthropicOfficial: {"NewClient": true},
	openAICommunity:   {"NewClient": true, "NewClientWithConfig": true, "NewOrgClient": true},
	googleGenAI:       {"NewClient": true},
}

// Model calls by the end of the call expression.
var modelCalls = map[string][]string{
	openAIOfficial:    {"Chat.Completions.New", "Chat.Completions.NewStreaming", "Responses.New", "Responses.NewStreaming"},
	anthropicOfficial: {"Messages.New", "Messages.NewStreaming"},
	openAICommunity:   {"CreateChatCompletion", "CreateChatCompletionStream", "CreateResponse", "CreateResponseStream"},
	googleGenAI:       {"Models.GenerateContent", "Models.GenerateContentStream"},
}

// Parameter types that show a model call when the service is held in a field or variable of its own.
var modelParams = map[string]string{
	"ChatCompletionNewParams": "Chat.Completions.",
	"ResponseNewParams":       "Responses.",
	"MessageNewParams":        "Messages.",
	"BetaMessageNewParams":    "Beta.Messages.",
}

var genAIChatCalls = map[string]bool{"SendMessage": true, "SendMessageStream": true, "Send": true, "SendStream": true}

var majorVersion = regexp.MustCompile(`^v\d+$`)

// defaultName is the package name of an import without a name of its own.
func defaultName(importPath string) string {
	switch library := libraryOf(importPath); {
	case importPath == sdkModule:
		return "zoroval"
	case library == openAICommunity:
		return "openai"
	case library == openAIOfficial && isRoot(importPath, library):
		return "openai"
	case library == anthropicOfficial && isRoot(importPath, library):
		return "anthropic"
	}
	base := path.Base(importPath)
	if majorVersion.MatchString(base) {
		base = path.Base(path.Dir(importPath))
	}
	return strings.TrimPrefix(base, "go-")
}

// isRoot reports whether the path is the library's main package, not a package below it.
func isRoot(importPath, library string) bool {
	for _, l := range libraries {
		if l.name == library {
			return strings.TrimSuffix(l.root.FindString(importPath), "/") == importPath
		}
	}
	return false
}

// Web frameworks and servers, by import path and the call that makes one.
var serverCalls = []struct {
	name, path string
	calls      map[string]bool
}{
	{"net-http", "net/http", map[string]bool{"ListenAndServe": true, "ListenAndServeTLS": true, "Serve": true, "ServeTLS": true}},
	{"gin", "github.com/gin-gonic/gin", map[string]bool{"New": true, "Default": true}},
	{"echo", "github.com/labstack/echo", map[string]bool{"New": true}},
	{"fiber", "github.com/gofiber/fiber", map[string]bool{"New": true}},
	{"fasthttp", "github.com/valyala/fasthttp", map[string]bool{"ListenAndServe": true, "Serve": true}},
	{"grpc", "google.golang.org/grpc", map[string]bool{"NewServer": true}},
}

func serverOf(importPath, call string) string {
	for _, s := range serverCalls {
		if base := strings.TrimSuffix(importPath, "/"+path.Base(importPath)); s.calls[call] &&
			(importPath == s.path || base == s.path && majorVersion.MatchString(path.Base(importPath))) {
			return s.name
		}
	}
	return ""
}

var otherTracing = map[string]*regexp.Regexp{
	"langfuse":      regexp.MustCompile(`(^|[/-])langfuse([/-]|$)`),
	"langsmith":     regexp.MustCompile(`(^|/)langsmith(-go)?(/|$)`),
	"openllmetry":   regexp.MustCompile(`^github\.com/traceloop/`),
	"openinference": regexp.MustCompile(`^github\.com/(?i:arize-ai)/openinference(/|$)`),
}

// Frameworks that call a model through a client of their own.
var frameworks = []string{"github.com/tmc/langchaingo", "github.com/cloudwego/eino", "github.com/firebase/genkit"}

var dotenvLoaders = map[string]bool{"github.com/joho/godotenv": true, "github.com/joho/godotenv/autoload": true, "github.com/subosito/gotenv": true}

type requirement struct{ path, version string }

type goMod struct {
	module, goVersion string
	requires          []requirement // direct ones
}

func parseGoMod(text string) goMod {
	var m goMod
	block := ""
	for _, line := range strings.Split(text, "\n") {
		line, comment, _ := strings.Cut(line, "//")
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if block == "" && len(fields) >= 2 && fields[1] == "(" {
			block = fields[0]
			continue
		}
		if fields[0] == ")" {
			block = ""
			continue
		}
		directive := block
		if directive == "" {
			directive, fields = fields[0], fields[1:]
		}
		switch {
		case directive == "module" && len(fields) > 0:
			m.module = strings.Trim(fields[0], "\"`")
		case directive == "go" && len(fields) > 0:
			m.goVersion = fields[0]
		case directive == "require" && len(fields) > 1 && strings.TrimSpace(comment) != "indirect":
			m.requires = append(m.requires, requirement{strings.Trim(fields[0], "\"`"), fields[1]})
		}
	}
	return m
}
