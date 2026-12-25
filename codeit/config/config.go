// Package config reads codeit's settings: which model to use, where its
// provider is, and what may run without asking.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/mind-vm/thinking-core/llm"
)

// Provider is an OpenAI-wire endpoint. The key itself never sits in a
// settings file, only the name of the variable that holds it.
type Provider struct {
	BaseURL string `json:"base_url"`
	KeyEnv  string `json:"key_env"`
}

// Model is what codeit knows about one model beyond its name.
type Model struct {
	// Channel is how scripts travel: "text" or "tool" (ADR-0040).
	Channel string `json:"channel,omitempty"`
	// ContextWindow is the served window in tokens. Zero is unknown, and then
	// nothing is sized to it: providers do not report it, and a guess that is
	// too high fails only once a session is long.
	ContextWindow int `json:"context_window,omitempty"`
}

// Settings is the whole configuration.
type Settings struct {
	// Model is "name" at the default provider or "provider:name".
	Model    string `json:"model,omitempty"`
	Provider string `json:"provider,omitempty"`
	// Mode is the approval mode a session starts in; see agent.Mode.
	Mode string `json:"mode,omitempty"`
	// Language is what the model writes its scripts in, "javascript" or
	// "python", for new sessions.
	Language string `json:"language,omitempty"`
	// AllowCommands are command names exec() may run without asking.
	AllowCommands []string `json:"allow_commands,omitempty"`
	// AskTokens is how many tokens a message uses before a person is asked
	// whether to go on; 0 never asks. See agent.Config.
	AskTokens int                 `json:"ask_tokens"`
	Providers map[string]Provider `json:"providers,omitempty"`
	// Models is keyed by the model's name without provider or vendor path.
	Models map[string]Model `json:"models,omitempty"`
}

// Defaults are the settings with no file present.
func Defaults() Settings {
	return Settings{
		// Fast before big: an agent takes many short turns, and their latency
		// is what the app feels like (PLAN.md, section 8).
		Model:    "glm-5.3-flash",
		Provider: "melious",
		Mode:     "ask",
		// Until whole tasks have been compared (ADR-0043).
		Language: "javascript",
		// The user's choice. Solved runs on real bugs took 2.2M in the median,
		// so many are asked about once or twice.
		AskTokens: 1_000_000,
		Providers: map[string]Provider{
			"melious":    {BaseURL: "https://api.melious.ai/v1", KeyEnv: "MELIOUS_API_KEY"},
			"openrouter": {BaseURL: "https://openrouter.ai/api/v1", KeyEnv: "OPENROUTER_API_KEY"},
			"openai":     {BaseURL: "https://api.openai.com/v1", KeyEnv: "OPENAI_API_KEY"},
		},
		Models: map[string]Model{
			// Measured in docs/bench/03-action-channel.md. Everything else
			// stays on text, which works with any model.
			"glm-5.3-flash":       {Channel: "tool"},
			"deepseek-v4.1-flash": {Channel: "tool"},
		},
	}
}

const fileName = "settings.json"

// Load reads home/settings.json (home is ~/.codeit) and then the project's
// .codeit/settings.json over the defaults. Warnings are for the user.
//
// A project file may choose the model and nothing else. It arrives with a
// checkout, so whoever wrote the repository wrote it: a provider there could
// send the user's key anywhere, and a mode or an allowed command would let it
// run code nobody approved.
func Load(home, root string) (Settings, []string, error) {
	s := Defaults()
	if err := readInto(filepath.Join(home, fileName), &s); err != nil {
		return s, nil, err
	}
	var p Settings
	path := filepath.Join(root, ".codeit", fileName)
	if err := readInto(path, &p); err != nil {
		return s, nil, err
	}
	var warnings []string
	if p.Provider != "" || p.Mode != "" || p.Language != "" || p.AllowCommands != nil || p.AskTokens != 0 || p.Providers != nil || p.Models != nil {
		warnings = append(warnings, fmt.Sprintf("%s: only \"model\" is read from a project; the rest belongs in %s", path, filepath.Join(home, fileName)))
	}
	if p.Model != "" {
		s.Model = p.Model
	}
	return s, warnings, nil
}

// readInto decodes path over s, so maps gain entries and keep the defaults
// they do not name. A missing file changes nothing.
func readInto(path string, s *Settings) error {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	dec := json.NewDecoder(strings.NewReader(string(b)))
	// A misspelt "allow_comands" must not read as "nothing is allowed".
	dec.DisallowUnknownFields()
	if err := dec.Decode(s); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// Resolved is a model ready to be called.
type Resolved struct {
	Provider string
	ID       string
	Model
	Client llm.Client
	// Secret is the provider's key, for a redactor and nothing else.
	Secret string
}

// Resolve finds the provider of spec ("name" or "provider:name"; empty is
// Settings.Model) and builds its client.
func (s Settings) Resolve(spec string, getenv func(string) string) (Resolved, error) {
	if spec == "" {
		spec = s.Model
	}
	provider, id := s.Provider, spec
	// Only a known provider is a prefix: model names carry colons themselves
	// ("glm-5.3-flash:nitro").
	if p, rest, ok := strings.Cut(spec, ":"); ok {
		if _, known := s.Providers[p]; known {
			provider, id = p, rest
		}
	}
	p, ok := s.Providers[provider]
	if !ok {
		return Resolved{}, fmt.Errorf("unknown provider %q", provider)
	}
	if id == "" {
		return Resolved{}, errors.New("no model named")
	}
	key := getenv(p.KeyEnv)
	if key == "" {
		return Resolved{}, fmt.Errorf("%s is not set; provider %s needs it", p.KeyEnv, provider)
	}
	client, err := llm.NewOpenAI(llm.Config{APIKey: key, BaseURL: p.BaseURL, ChatModel: id})
	if err != nil {
		return Resolved{}, err
	}
	return Resolved{Provider: provider, ID: id, Model: s.Models[bareName(id)], Client: client, Secret: key}, nil
}

// bareName drops a router's vendor path and variant: z-ai/glm-5.3-flash:nitro
// is glm-5.3-flash.
func bareName(id string) string {
	id = id[strings.LastIndex(id, "/")+1:]
	if i := strings.IndexAny(id, ":@"); i >= 0 {
		id = id[:i]
	}
	return strings.ToLower(id)
}
