package main

import (
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	slowDownStep = 5 * time.Second // added each time the server says it is asked too often
	callTimeout  = 15 * time.Second
)

type loginOptions struct {
	root, envFile, name, appURL    string
	noBrowser, replace, allowNoGit bool
	timeout                        time.Duration
}

// login gets an ingest key, after a person approves it in the browser or with a setup code, and writes it
// to a git-ignored env file. The key is never printed.
func (a *app) login(o loginOptions) int {
	path := envPath(o.root, o.envFile)
	file := filepath.Base(path)
	a.progressStarted(o.appURL)

	if !o.replace {
		if a.getenv(keyVar) != "" {
			a.say("%s is already set in the environment. Nothing to do (use --replace for a new key).", keyVar)
			return 0
		}
		names, _ := envNames(path)
		if slices.Contains(names, keyVar) {
			a.say("%s is already in %s. Nothing to do (use --replace for a new key).", keyVar, file)
			return 0
		}
		if slices.Contains(names, urlVar) { // before a setup code is used up
			a.say("%s already sets %s; use --replace to let login set it. Nothing was written.", file, urlVar)
			return 1
		}
	}
	// Check the file before asking anyone to approve anything.
	if err := checkEnvFile(path, o.root, o.allowNoGit); err != nil {
		a.say("Cannot write the key to %s: %v.", file, err)
		return 1
	}

	name := o.name
	if name == "" {
		root, _ := realPath(o.root)
		name = filepath.Base(root) + " (agent)"
	}
	if r := []rune(name); len(r) > 120 {
		name = string(r[:120])
	}
	code := a.setupCode()
	payload := object{"name": name}
	if code != "" {
		payload["setup_code"] = code
	}
	base := strings.TrimRight(o.appURL, "/")
	status, body := a.post(base+"/api/agent-connect", payload, callTimeout)
	if code != "" && status >= 400 && status < 500 {
		message := orDefault(text(body, "message"), orDefault(text(body, "error"), text(body, "detail")))
		message = strings.ReplaceAll(message, code, "[setup code]")
		a.say("%s", orDefault(message, "The setup code was not accepted. Ask the developer to copy a fresh prompt from Zoroval."))
		return 1
	}
	device := text(body, "device_code") // stays in memory
	if status != 200 || device == "" {
		a.say("Could not start sign-in at %s (status %s).", o.appURL, statusText(status, "no connection"))
		return 1
	}
	interval := secondsOr(number(body, "interval"), 3)
	deadline := a.now().Add(min(secondsOr(number(body, "expires_in"), 600), o.timeout))
	approved := body["approved"] == true
	handle, project := text(body, "handle"), text(body, "project_name")
	if !approved {
		link := orDefault(text(body, "verification_uri_complete"), text(body, "verification_uri"))
		a.say("Open this link and approve the request named \"%s\":\n  %s\nCheck that the page shows the code %s.",
			name, link, show(text(body, "user_code")))
		if !o.noBrowser && a.terminal && a.getenv("CI") == "" {
			a.openBrowser(link)
		}
	}

	wait := !approved // an approved request has its key ready
	for {
		if !a.now().Before(deadline) {
			a.say("The request expired before it was approved. Run `%s login` again.", command)
			return 1
		}
		if wait {
			a.sleep(interval)
		}
		wait = true
		status, body = a.post(base+"/api/agent-connect/token", object{"device_code": device}, callTimeout)
		if status == 200 && text(body, "key") != "" {
			break
		}
		switch status {
		case 429:
			interval += slowDownStep
		case 410:
			switch text(body, "status") {
			case "denied":
				a.say("The request was denied in the app.")
			case "used":
				a.say("This request was already used. Run `%s login` again.", command)
			default:
				a.say("The request expired. Run `%s login` again.", command)
			}
			return 1
		}
		// 202 is not approved yet. Anything else, such as a lost connection, is tried again.
	}

	key := strings.TrimSpace(text(body, "key"))
	id := keyID(key)
	if id == "" {
		a.say("The server returned a key in an unknown format; nothing was written.")
		return 1
	}
	ingestURL := text(body, "ingest_url")
	if strings.TrimRight(ingestURL, "/") == defaultIngestURL {
		ingestURL = ""
	}
	if ingestURL != "" && !ingestURLOK(ingestURL) {
		a.say("The server returned an ingest URL that does not use https. Nothing was written; revoke key %s in the app.", id)
		return 1
	}
	// The file could have changed while we waited.
	err := checkEnvFile(path, o.root, o.allowNoGit)
	if err == nil && !o.replace {
		if names, _ := envNames(path); slices.Contains(names, keyVar) || slices.Contains(names, urlVar) {
			a.say("%s already sets %s or %s; use --replace. Nothing was written; revoke key %s in the app.", file, keyVar, urlVar, id)
			return 1
		}
	}
	if err == nil {
		err = writeKey(path, key, ingestURL)
	}
	if err != nil {
		a.say("Cannot write the key to %s: %v. Nothing was written; revoke key %s in the app.", file, err, id)
		return 1
	}
	projectKey := text(body, "project_key")
	a.say("Key written to %s as %s (key id %s, project %s). The key is not shown. File mode is 600.", file, keyVar, id, show(projectKey))
	if approved {
		project = orDefault(project, orDefault(text(body, "project_name"), show(projectKey)))
		a.say("%s connected to %s", orDefault(handle, "Setup code"), project)
	}
	if ingestURL != "" {
		a.say("%s was written too (%s).", urlVar, ingestURL)
	}
	a.say("Next: load the env file when your app starts (%s) and run `%s doctor`.", loadEnvHint, command)
	return 0
}

const loadEnvHint = "Go does not read it by itself; for example with github.com/joho/godotenv, ignoring a missing file"

func secondsOr(n, fallback float64) time.Duration {
	if n <= 0 || math.IsNaN(n) {
		n = fallback
	}
	return time.Duration(min(n, 86400) * float64(time.Second))
}

func (a *app) logout(root, envFile string) int {
	path := envPath(root, envFile)
	file := filepath.Base(path)
	id := keyID(envValue(path, keyVar))
	removed, left, err := removeKey(path)
	if err != nil {
		a.say("Cannot change %s: %v.", file, withoutPath(err))
		return 1
	}
	message := "No lines written by `zoroval login` in " + file + "."
	if len(removed) > 0 {
		message = "Removed " + strings.Join(removed, ", ") + " from " + file + "."
		if id != "" && !slices.Contains(left, keyVar) {
			message += " If key " + id + " is no longer used, revoke it in the app."
		}
	}
	if len(left) > 0 {
		message += " It still sets " + strings.Join(left, ", ") + ", which login did not write; remove it by hand if you want it gone."
	}
	a.say("%s", message)
	return 0
}

func withoutPath(err error) error {
	if pathErr, ok := err.(*os.PathError); ok {
		return pathErr.Err
	}
	return err
}
