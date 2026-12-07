// Package config manages application settings for the tickets daemon.
// Settings are stored as JSON in a settings.json file within the tickets directory.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
)

// Current holds the active settings for the running process. It is set once
// by Init at startup and is safe to read from any goroutine thereafter.
var Current *Settings

const settingsFileName = "settings.json"

// Settings holds configuration values for the tickets daemon. Each field's
// default value is declared in its `default` struct tag; Default() populates
// all fields automatically via reflection.
type Settings struct {
	// StaleThresholdMinutes is how many minutes before assuming an in-progress
	// ticket is abandoned. Defaults to 30.
	StaleThresholdMinutes int `json:"stale_threshold_minutes" default:"30"`

	// Editor is the name of the editor to use. Supported values: "cursor",
	// "vscode". Defaults to "cursor".
	Editor string `json:"editor" default:"cursor"`

	// Terminal is the name of the terminal to use. Supported values: "cmux",
	// "iterm2", "orca", "terminal". Defaults to "iterm2".
	Terminal string `json:"terminal" default:"iterm2"`

	// ModelImplement, ModelRefactor, and ModelReview set the Claude model used
	// for each ticket phase. ModelRespond is used when a ticket is in the
	// "responding" status and a worker is running the /cf-respond skill.
	// ModelMerge is used during the merging phase when the agent is invoked
	// to resolve rebase conflicts. Each value is a model ID or one of the
	// aliases in modelAliases. Empty string uses Claude's default model.
	ModelImplement string `json:"model_implement" default:"claude-sonnet-5-5"`
	ModelRefactor  string `json:"model_refactor" default:"claude-opus-5-5"`
	ModelReview    string `json:"model_review" default:"claude-opus-5-5"`
	ModelRespond   string `json:"model_respond" default:"claude-opus-5-5"`
	ModelMerge     string `json:"model_merge" default:"claude-opus-5-5"`

	// Effort is the effort level passed to Claude (e.g. "low", "normal",
	// "high"). Empty string uses Claude's default.
	Effort string `json:"effort" default:"high"`

	// TerminalTheme selects the colour scheme. See theme.Init for valid
	// values. Defaults to "tan".
	TerminalTheme string `json:"terminal_theme" default:"tan"`

	// UnsafeModeForLunatics auto-approves every agent permission request
	// without consulting claude-permissions-checker or the user. Agents can
	// then run any command and change any file the daemon can reach.
	// Defaults to false.
	UnsafeModeForLunatics bool `json:"unsafe_mode_for_lunatics" default:"false"`

	// WorktreeSetup is a shell command that a worker runs one time in each
	// ticket worktree before the first agent starts there, for example
	// "./bin/setup". The command runs with the worktree as its working
	// directory. If it fails, the ticket goes to user-review and no agent
	// runs. Empty means no command.
	WorktreeSetup string `json:"worktree_setup"`

	// OnlyPromptOnMerge stops a ticket for the user only when it is ready to
	// merge. Implement, refactor, and review runs advance without user-review,
	// and change requests from the review agent go to /cf-respond. Problems
	// (for example, an implement run with no commits) still go to
	// user-review. When false, every phase stops at user-review. Defaults to
	// true.
	OnlyPromptOnMerge bool `json:"only_prompt_on_merge" default:"true"`
}

// OnlyPromptOnMerge returns the OnlyPromptOnMerge setting of Current, or its
// default value if Current is not set.
func OnlyPromptOnMerge() bool {
	if Current == nil {
		return Default().OnlyPromptOnMerge
	}
	return Current.OnlyPromptOnMerge
}

// modelAliases maps short model names to full model IDs. The agent wrapper
// bundles an old Claude CLI that resolves these aliases to old models, so
// code-factory resolves them itself.
var modelAliases = map[string]string{
	"sonnet": "claude-sonnet-5-5",
	"opus":   "claude-opus-5-5",
	"haiku":  "claude-haiku-5-5",
}

// ResolveModel returns the full model ID for an alias in modelAliases, or
// name unchanged if it is not an alias.
func ResolveModel(name string) string {
	if id, ok := modelAliases[name]; ok {
		return id
	}
	return name
}

// ModelForWork returns the model ID for a work run, with aliases resolved.
// If status is "responding", ModelRespond is used regardless of phase (the
// worker is running /cf-respond). Otherwise the phase selects the model.
// Returns an empty string if none is set (meaning use Claude's default).
func (s *Settings) ModelForWork(status, phase string) string {
	if status == "responding" {
		return ResolveModel(s.ModelRespond)
	}
	switch phase {
	case "implement":
		return ResolveModel(s.ModelImplement)
	case "refactor":
		return ResolveModel(s.ModelRefactor)
	case "review":
		return ResolveModel(s.ModelReview)
	case "merging":
		return ResolveModel(s.ModelMerge)
	}
	return ""
}

// Path returns the full path to the settings file within ticketsDir.
func Path(ticketsDir string) string {
	return filepath.Join(ticketsDir, settingsFileName)
}

// Default returns a Settings struct populated with default values read from
// `default` struct tags. Adding a new field with a `default` tag is sufficient
// to make it appear in the generated settings.json — no other code changes
// are needed.
func Default() *Settings {
	s := &Settings{}
	v := reflect.ValueOf(s).Elem()
	t := v.Type()
	for i := range t.NumField() {
		tag := t.Field(i).Tag.Get("default")
		if tag == "" {
			continue
		}
		f := v.Field(i)
		switch f.Kind() {
		case reflect.String:
			f.SetString(tag)
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			n, err := strconv.ParseInt(tag, 10, 64)
			if err != nil {
				panic(fmt.Sprintf("config: bad default %q for int field %s: %v", tag, t.Field(i).Name, err))
			}
			f.SetInt(n)
		case reflect.Bool:
			b, err := strconv.ParseBool(tag)
			if err != nil {
				panic(fmt.Sprintf("config: bad default %q for bool field %s: %v", tag, t.Field(i).Name, err))
			}
			f.SetBool(b)
		}
	}
	return s
}

// Init loads settings from ticketsDir and stores them in Current. It must be
// called once before any code reads config.Current.
func Init(ticketsDir string) error {
	s, err := Load(ticketsDir)
	if err != nil {
		return err
	}
	Current = s
	return nil
}

// Load reads settings from a settings.json file in ticketsDir. If the file
// does not exist, defaults are returned. Fields absent from the file take their
// default values.
func Load(ticketsDir string) (*Settings, error) {
	path := Path(ticketsDir)

	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Default(), nil
		}
		return nil, err
	}

	// Start with defaults so that absent fields keep their default values.
	s := Default()
	if err := json.Unmarshal(data, s); err != nil {
		return nil, err
	}
	return s, nil
}

// Save writes the settings to a settings.json file in ticketsDir,
// creating the directory if it does not exist.
func Save(ticketsDir string, s *Settings) error {
	if err := os.MkdirAll(ticketsDir, 0755); err != nil {
		return err
	}

	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}

	return os.WriteFile(Path(ticketsDir), data, 0644)
}
