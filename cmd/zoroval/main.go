// Command zoroval sets up and checks Zoroval tracing in a Go project.
//
//	go run github.com/zoroval/zoroval-go/cmd/zoroval@latest <command>
//
// The commands are:
//
//	detect   report what this repo uses (JSON with --json); never prints secrets
//	login    sign in through the browser and write the ingest key to an env file
//	doctor   send a test trace and check the setup
//	logout   remove the lines login wrote (does not revoke the key)
package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

const (
	command          = "go run github.com/zoroval/zoroval-go/cmd/zoroval@latest"
	defaultAppURL    = "https://app.zoroval.com"
	defaultIngestURL = "https://ingest.zoroval.com"
	envFileHelp      = "git-ignored env file for the key (default: .env)"
)

var commands = []commandSpec{
	{
		name: "detect", help: "report what this repo uses (JSON with --json); never prints secrets", positional: "path",
		options: []option{{flags: []string{"--json"}, on: true, help: "print the report as JSON"}},
	},
	{
		name: "login", help: "sign in through the browser and write the ingest key to an env file",
		options: []option{
			{flags: []string{"--root"}, value: ".", help: "project folder (default: current folder)"},
			{flags: []string{"--env-file", "--file"}, value: ".env", help: envFileHelp},
			{flags: []string{"--name"}, help: "name shown on the approve page (default: '<folder> (agent)')"},
			{flags: []string{"--app-url"}, help: "default: ZOROVAL_APP_URL or " + defaultAppURL},
			{flags: []string{"--no-browser"}, on: true, help: "print the link only"},
			{flags: []string{"--replace"}, on: true, help: "replace a key that is already set"},
			{flags: []string{"--allow-no-git"}, on: true, help: "allow a folder that is not a git repository"},
			{flags: []string{"--timeout"}, value: "600", help: "seconds to wait for approval (default 600)"},
		},
	},
	{
		name: "logout", help: "remove the lines `zoroval login` wrote (does not revoke the key)",
		options: []option{
			{flags: []string{"--root"}, value: ".", help: "project folder (default: current folder)"},
			{flags: []string{"--env-file", "--file"}, value: ".env", help: "env file login wrote to (default: .env)"},
		},
	},
	{
		name: "doctor", help: "send a test trace and check the setup",
		options: []option{
			{flags: []string{"--root"}, value: ".", help: "project folder (default: current folder)"},
			{flags: []string{"--env-file", "--file"}, value: ".env", help: "env file with the key (default: .env)"},
			{flags: []string{"--ingest-url"}, help: "default: ZOROVAL_INGEST_URL or " + defaultIngestURL},
			{flags: []string{"--timeout"}, value: "30", help: "seconds to wait for the test batch (default 30)"},
			{flags: []string{"--wait"}, value: "0", help: "seconds to wait for the first app trace (default 0)"},
			{flags: []string{"--no-test-trace"}, on: true, help: "only read status"},
			{flags: []string{"--json"}, on: true, help: "print the checks as JSON"},
		},
	},
}

func main() { os.Exit(newApp().run(os.Args[1:])) }

// run returns the exit code: 0 for success, 1 for a failed command, 2 for wrong usage.
func (a *app) run(argv []string) int {
	name, v, err := parseArgs(argv, commands, version())
	var help helpText
	var usage *usageError
	switch {
	case errors.As(err, &help):
		fmt.Fprint(a.out, string(help))
		return 0
	case errors.As(err, &usage):
		return a.usage(usage)
	}
	root, envFile := orDefault(v["--root"], "."), v["--env-file"]
	switch name {
	case "detect":
		return a.detect(orDefault(v["path"], "."), v["--json"] != "")
	case "login":
		timeout, err := seconds(v, "--timeout", name)
		if err != nil {
			return a.usage(err)
		}
		return a.login(loginOptions{
			root: root, envFile: envFile, name: v["--name"],
			appURL:    orDefault(v["--app-url"], a.appURL()),
			noBrowser: v["--no-browser"] != "", replace: v["--replace"] != "", allowNoGit: v["--allow-no-git"] != "",
			timeout: timeout,
		})
	case "logout":
		return a.logout(root, envFile)
	}
	timeout, err1 := seconds(v, "--timeout", name)
	wait, err2 := seconds(v, "--wait", name)
	for _, err := range []*usageError{err1, err2} {
		if err != nil {
			return a.usage(err)
		}
	}
	return a.doctor(doctorOptions{
		root: root, envFile: envFile, ingestURL: v["--ingest-url"],
		timeout: timeout, wait: wait, skipTestTrace: v["--no-test-trace"] != "", json: v["--json"] != "",
	})
}

func (a *app) usage(e *usageError) int {
	fmt.Fprintf(a.errOut, "%s\nzoroval: error: %s\n", e.usage, e.message)
	return 2
}

func orDefault(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

func envPath(root, envFile string) string {
	if filepath.IsAbs(envFile) {
		return envFile
	}
	return filepath.Join(root, envFile)
}
