package kimi

// The configuration of the home of brigada's own. The CLI runs no
// session without a default_model and its [models] record in the
// config.toml it reads (requireConfiguredModel, buildModel and
// resolveModelForReady, kimi-code 2.10.1, read 2026-12-20), and its
// /login flow writes those into the user's own config.toml; so the home
// of a job carries a config.toml built from the user's, holding the
// model and sign-in wiring and nothing else. A hook of the user's lives
// in that file too (a [[hooks]] table, HooksConfigSchema), beside MCP
// servers, services and permissions: none of them is copied.

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/BurntSushi/toml"
)

const (
	// configFile is the CLI's configuration, in the user's kimi home and
	// in the home of brigada's own.
	configFile = "config.toml"
	// stalePolicyFile is what an earlier build of brigada wrote into the
	// home of brigada's own. A policy.toml is inert in a kimi home: kimi
	// 2.10.1 reads one from its managed root alone (resolveManagedRoot:
	// /etc/kimi/code), never from KIMI_CODE_HOME. brigada writes none and
	// removes the one it wrote.
	stalePolicyFile = "policy.toml"
)

// ownedHeader heads the file brigada writes.
const ownedHeader = "# brigada writes this file for a repository job's kimi session: the model and sign-in wiring of the user's own config.toml, and nothing else. An edit here is overwritten.\n"

// ownedConfig is the file brigada writes, as it is written: the user's
// default_model, the [models] records and the [providers] entries they
// name. A field is written only when the user's file holds it, with the
// value it holds there. The order is the order of the fields, and maps
// are written sorted, so the bytes depend on the user's file alone: not
// on the job, not on the environment.
type ownedConfig struct {
	DefaultModel *string                   `toml:"default_model"`
	Models       map[string]*ownedModel    `toml:"models"`
	Providers    map[string]*ownedProvider `toml:"providers"`
}

// ownedModel is one [models.<alias>] record: the fields the CLI's
// buildModel, effectiveModelConfig, resolveModelProtocol,
// resolveEndpointBaseUrl and resolveModelAuthMaterial read, under the
// snake-case names its own writer gives them (camelToSnake), and no
// other. A model may carry its own endpoint and sign-in (a model without
// a provider: isProviderlessModel), so base_url, api_key and oauth are
// among them.
type ownedModel struct {
	Provider         *string         `toml:"provider"`
	ProviderID       *string         `toml:"provider_id"`
	Model            *string         `toml:"model"`
	Name             *string         `toml:"name"`
	Aliases          *[]string       `toml:"aliases"`
	Protocol         *string         `toml:"protocol"`
	MaxContextSize   *int64          `toml:"max_context_size"`
	MaxInputSize     *int64          `toml:"max_input_size"`
	MaxOutputSize    *int64          `toml:"max_output_size"`
	Capabilities     *[]string       `toml:"capabilities"`
	DisplayName      *string         `toml:"display_name"`
	ReasoningKey     *string         `toml:"reasoning_key"`
	AdaptiveThinking *bool           `toml:"adaptive_thinking"`
	BetaAPI          *bool           `toml:"beta_api"`
	SupportEfforts   *[]string       `toml:"support_efforts"`
	DefaultEffort    *string         `toml:"default_effort"`
	OffEffort        *string         `toml:"off_effort"`
	BaseURL          *string         `toml:"base_url"`
	APIKey           *string         `toml:"api_key"`
	OAuth            *ownedOAuth     `toml:"oauth"`
	Overrides        *ownedOverrides `toml:"overrides"`
}

// ownedOverrides is a model's overrides table, the fields of the CLI's
// ModelOverrideSchema: the same record's sizes, capabilities and effort
// settings over again.
type ownedOverrides struct {
	MaxContextSize   *int64    `toml:"max_context_size"`
	MaxInputSize     *int64    `toml:"max_input_size"`
	MaxOutputSize    *int64    `toml:"max_output_size"`
	Capabilities     *[]string `toml:"capabilities"`
	DisplayName      *string   `toml:"display_name"`
	ReasoningKey     *string   `toml:"reasoning_key"`
	AdaptiveThinking *bool     `toml:"adaptive_thinking"`
	SupportEfforts   *[]string `toml:"support_efforts"`
	DefaultEffort    *string   `toml:"default_effort"`
	OffEffort        *string   `toml:"off_effort"`
}

// ownedProvider is one [providers.<id>] entry a copied model names:
// the fields the CLI resolves a provider's endpoint and sign-in from —
// its type, its base URL, the variable or the value of its key and its
// OAuth reference (ProviderConfigSchema, OAuthRefSchema) — and no
// other: no env sub-table, no custom headers, no model source.
type ownedProvider struct {
	Type      *string     `toml:"type"`
	BaseURL   *string     `toml:"base_url"`
	APIKeyEnv *string     `toml:"api_key_env"`
	APIKey    *string     `toml:"api_key"`
	OAuth     *ownedOAuth `toml:"oauth"`
}

// ownedOAuth is a provider's or a model's oauth table: OAuthRefSchema.
// With api_key = "" beside it, it is how the CLI's /login records the
// managed provider's sign-in (applyManagedKimiCodeConfig).
type ownedOAuth struct {
	Storage   *string `toml:"storage"`
	Key       *string `toml:"key"`
	OAuthHost *string `toml:"oauth_host"`
}

// writeOwnedHome puts the home of brigada's own in order: its
// config.toml holds the wiring of the user's config.toml in user, a kimi
// home, and the policy.toml of an earlier build is gone. An error names
// a path.
func writeOwnedHome(home, user string) error {
	config, err := readOwnedConfig(filepath.Join(user, configFile))
	if err != nil {
		return err
	}
	data, err := config.bytes()
	if err != nil {
		return err
	}
	if err := writeFileAtomic(filepath.Join(home, configFile), data); err != nil {
		return err
	}
	// The link goes, never its target; nothing else is touched.
	if err := os.Remove(filepath.Join(home, stalePolicyFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove %s: %w", filepath.Join(home, stalePolicyFile), err)
	}
	return nil
}

// readOwnedConfig returns the file brigada writes for the config.toml
// in user, a kimi home. No file, or an empty one, is no wiring: the file
// brigada writes holds none, and the CLI's own environment overlay
// (KIMI_MODEL_NAME) is then the user's way to a model. A file that is
// not TOML, or a whitelisted field of another type, is an error naming
// the path and the kind — never a value of the file.
func readOwnedConfig(path string) (*ownedConfig, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return &ownedConfig{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return ownedFromBytes(data, path)
}

// ownedFromBytes is the file brigada writes for a configuration read as
// bytes; a blank one is no wiring. The bytes of the home of brigada's
// own are read back through it as any other configuration.
func ownedFromBytes(data []byte, path string) (*ownedConfig, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return &ownedConfig{}, nil
	}
	var doc table
	if err := toml.Unmarshal(data, &doc); err != nil {
		return nil, configError(path, err)
	}
	return ownedFrom(doc, path)
}

// configError is a failure to read the user's configuration as brigada
// needs it: the path and the kind. A parse error carries its line and
// column alone — the parser's message may quote the file — and a field
// of the wrong type carries the decoder's message, which names the key
// and the two types and no value.
func configError(path string, err error) error {
	var parse toml.ParseError
	if errors.As(err, &parse) {
		return fmt.Errorf("%s is not TOML: a parse error at line %d, column %d", path, parse.Position.Line, parse.Position.Col)
	}
	return fmt.Errorf("%s: %w", path, err)
}

// table is a TOML table as the decoder yields it.
type table map[string]any

// field is a whitelisted key under the two spellings the CLI reads a
// table's keys in: snake_case, which its own writer gives them, and
// camelCase, since snakeToCamel turns the one into the other and leaves
// the other as it is.
type field struct{ snake, camel string }

var (
	fDefaultModel     = field{"default_model", "defaultModel"}
	fModels           = field{"models", "models"}
	fProviders        = field{"providers", "providers"}
	fProvider         = field{"provider", "provider"}
	fProviderID       = field{"provider_id", "providerId"}
	fModel            = field{"model", "model"}
	fName             = field{"name", "name"}
	fAliases          = field{"aliases", "aliases"}
	fProtocol         = field{"protocol", "protocol"}
	fMaxContextSize   = field{"max_context_size", "maxContextSize"}
	fMaxInputSize     = field{"max_input_size", "maxInputSize"}
	fMaxOutputSize    = field{"max_output_size", "maxOutputSize"}
	fCapabilities     = field{"capabilities", "capabilities"}
	fDisplayName      = field{"display_name", "displayName"}
	fReasoningKey     = field{"reasoning_key", "reasoningKey"}
	fAdaptiveThinking = field{"adaptive_thinking", "adaptiveThinking"}
	fBetaAPI          = field{"beta_api", "betaApi"}
	fSupportEfforts   = field{"support_efforts", "supportEfforts"}
	fDefaultEffort    = field{"default_effort", "defaultEffort"}
	fOffEffort        = field{"off_effort", "offEffort"}
	fBaseURL          = field{"base_url", "baseUrl"}
	fAPIKey           = field{"api_key", "apiKey"}
	fOAuth            = field{"oauth", "oauth"}
	fOverrides        = field{"overrides", "overrides"}
	fType             = field{"type", "type"}
	fAPIKeyEnv        = field{"api_key_env", "apiKeyEnv"}
	fStorage          = field{"storage", "storage"}
	fKey              = field{"key", "key"}
	fOAuthHost        = field{"oauth_host", "oauthHost"}
)

// lookup is a field of a table: the snake-case spelling when the table
// holds it, else the camel-case one.
func lookup(t table, f field) (any, bool) {
	if v, ok := t[f.snake]; ok {
		return v, true
	}
	v, ok := t[f.camel]
	return v, ok
}

// optional reads a field: nil when the table does not hold it, else its
// value. A value of another TOML type is an error naming the key and the
// type it was to have.
func optional[T any](t table, f field, where string) (*T, error) {
	v, ok := lookup(t, f)
	if !ok {
		return nil, nil
	}
	typed, ok := v.(T)
	if !ok {
		return nil, fmt.Errorf("%s: %s is not %s", where, f.snake, tomlKind[T]())
	}
	return &typed, nil
}

// stringList reads a field that is an array of strings.
func stringList(t table, f field, where string) (*[]string, error) {
	v, ok := lookup(t, f)
	if !ok {
		return nil, nil
	}
	items, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("%s: %s is not an array of strings", where, f.snake)
	}
	out := make([]string, len(items))
	for i, item := range items {
		s, ok := item.(string)
		if !ok {
			return nil, fmt.Errorf("%s: %s is not an array of strings", where, f.snake)
		}
		out[i] = s
	}
	return &out, nil
}

// tomlKind names, for an error, the TOML type a Go type reads.
func tomlKind[T any]() string {
	switch any(*new(T)).(type) {
	case string:
		return "a string"
	case int64:
		return "an integer"
	case bool:
		return "a boolean"
	case map[string]any:
		return "a table"
	}
	return "of the expected type"
}

// reader reads the whitelisted fields of one table, keeping the first
// failure so that a record is read in one pass.
type reader struct {
	t     table
	where string
	err   error
}

func (r *reader) fail(err error) {
	if err != nil && r.err == nil {
		r.err = err
	}
}

func (r *reader) str(f field) *string {
	v, err := optional[string](r.t, f, r.where)
	r.fail(err)
	return v
}

func (r *reader) int(f field) *int64 {
	v, err := optional[int64](r.t, f, r.where)
	r.fail(err)
	return v
}

func (r *reader) bool(f field) *bool {
	v, err := optional[bool](r.t, f, r.where)
	r.fail(err)
	return v
}

func (r *reader) list(f field) *[]string {
	v, err := stringList(r.t, f, r.where)
	r.fail(err)
	return v
}

// sub reads a field that is a table, nil when absent.
func (r *reader) sub(f field) table {
	v, err := optional[map[string]any](r.t, f, r.where)
	r.fail(err)
	if v == nil {
		return nil
	}
	return *v
}

// ownedFrom builds the file brigada writes out of the user's
// configuration, a decoded document: default_model, the [models] records
// and the [providers] entries they name. The default model is the user's
// when it names a copied record and is omitted otherwise — brigada
// chooses none, so a job without a model= is refused by the CLI as it is
// on the user's own file, and never run on a model the user did not
// choose.
func ownedFrom(doc table, path string) (*ownedConfig, error) {
	top := reader{t: doc, where: path}
	config := &ownedConfig{DefaultModel: top.str(fDefaultModel)}
	rawModels, rawProviders := top.sub(fModels), top.sub(fProviders)
	if top.err != nil {
		return nil, top.err
	}
	referenced := map[string]bool{}
	for alias, raw := range rawModels {
		model, err := ownedModelOf(alias, raw, path)
		if err != nil {
			return nil, err
		}
		if config.Models == nil {
			config.Models = map[string]*ownedModel{}
		}
		config.Models[alias] = model
		for _, name := range []*string{model.ProviderID, model.Provider} {
			if name != nil && *name != "" {
				referenced[*name] = true
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(referenced)) {
		raw, ok := rawProviders[name]
		if !ok {
			continue
		}
		provider, err := ownedProviderOf(name, raw, path)
		if err != nil {
			return nil, err
		}
		if config.Providers == nil {
			config.Providers = map[string]*ownedProvider{}
		}
		config.Providers[name] = provider
	}
	if config.DefaultModel != nil && config.Models[*config.DefaultModel] == nil {
		config.DefaultModel = nil
	}
	return config, nil
}

// ownedModelOf reads one [models.<alias>] record.
func ownedModelOf(alias string, raw any, path string) (*ownedModel, error) {
	t, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s: [models.%s] is not a table", path, alias)
	}
	r := reader{t: t, where: fmt.Sprintf("%s: [models.%s]", path, alias)}
	m := &ownedModel{
		Provider:         r.str(fProvider),
		ProviderID:       r.str(fProviderID),
		Model:            r.str(fModel),
		Name:             r.str(fName),
		Aliases:          r.list(fAliases),
		Protocol:         r.str(fProtocol),
		MaxContextSize:   r.int(fMaxContextSize),
		MaxInputSize:     r.int(fMaxInputSize),
		MaxOutputSize:    r.int(fMaxOutputSize),
		Capabilities:     r.list(fCapabilities),
		DisplayName:      r.str(fDisplayName),
		ReasoningKey:     r.str(fReasoningKey),
		AdaptiveThinking: r.bool(fAdaptiveThinking),
		BetaAPI:          r.bool(fBetaAPI),
		SupportEfforts:   r.list(fSupportEfforts),
		DefaultEffort:    r.str(fDefaultEffort),
		OffEffort:        r.str(fOffEffort),
		BaseURL:          r.str(fBaseURL),
		APIKey:           r.str(fAPIKey),
	}
	if overrides := r.sub(fOverrides); overrides != nil && r.err == nil {
		o := reader{t: overrides, where: r.where + ": [overrides]"}
		m.Overrides = &ownedOverrides{
			MaxContextSize:   o.int(fMaxContextSize),
			MaxInputSize:     o.int(fMaxInputSize),
			MaxOutputSize:    o.int(fMaxOutputSize),
			Capabilities:     o.list(fCapabilities),
			DisplayName:      o.str(fDisplayName),
			ReasoningKey:     o.str(fReasoningKey),
			AdaptiveThinking: o.bool(fAdaptiveThinking),
			SupportEfforts:   o.list(fSupportEfforts),
			DefaultEffort:    o.str(fDefaultEffort),
			OffEffort:        o.str(fOffEffort),
		}
		r.fail(o.err)
	}
	oauth, err := ownedOAuthOf(mustLookup(t, fOAuth), r.where)
	if err != nil {
		return nil, err
	}
	m.OAuth = oauth
	if r.err != nil {
		return nil, r.err
	}
	return m, nil
}

// ownedProviderOf reads one [providers.<id>] entry.
func ownedProviderOf(name string, raw any, path string) (*ownedProvider, error) {
	t, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s: [providers.%s] is not a table", path, name)
	}
	r := reader{t: t, where: fmt.Sprintf("%s: [providers.%s]", path, name)}
	p := &ownedProvider{
		Type:      r.str(fType),
		BaseURL:   r.str(fBaseURL),
		APIKeyEnv: r.str(fAPIKeyEnv),
		APIKey:    r.str(fAPIKey),
	}
	oauth, err := ownedOAuthOf(mustLookup(t, fOAuth), r.where)
	if err != nil {
		return nil, err
	}
	p.OAuth = oauth
	if r.err != nil {
		return nil, r.err
	}
	return p, nil
}

// mustLookup is a field's value, nil when the table does not hold it:
// for the one reader that takes the value itself.
func mustLookup(t table, f field) any {
	v, _ := lookup(t, f)
	return v
}

// ownedOAuthOf reads an oauth table: its storage and key are required by
// the CLI's schema and copied as they are, its host when it is there.
func ownedOAuthOf(v any, where string) (*ownedOAuth, error) {
	if v == nil {
		return nil, nil
	}
	t, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s: oauth is not a table", where)
	}
	r := reader{t: t, where: where + ": [oauth]"}
	o := &ownedOAuth{
		Storage:   r.str(fStorage),
		Key:       r.str(fKey),
		OAuthHost: r.str(fOAuthHost),
	}
	if r.err != nil {
		return nil, r.err
	}
	return o, nil
}

// bytes is the file as brigada writes it.
func (c *ownedConfig) bytes() ([]byte, error) {
	var b bytes.Buffer
	b.WriteString(ownedHeader)
	if err := toml.NewEncoder(&b).Encode(c); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// writeFileAtomic makes path hold data: nothing is written when a
// regular file there already holds exactly those bytes; otherwise a
// temporary file in the same directory (mode 0600) is renamed into
// place, so that two builders at once both succeed, a file left partial
// or corrupt by an earlier run is replaced whole, and no CLI ever reads
// a half-written file. A link at the path is replaced, never followed.
func writeFileAtomic(path string, data []byte) (err error) {
	if info, statErr := os.Lstat(path); statErr == nil && info.Mode().IsRegular() {
		if current, readErr := os.ReadFile(path); readErr == nil && bytes.Equal(current, data) {
			return nil
		}
	} else if statErr != nil && !errors.Is(statErr, fs.ErrNotExist) {
		return fmt.Errorf("read %s: %w", path, statErr)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".brigada-config-")
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	defer func() {
		if err != nil {
			os.Remove(tmp.Name())
		}
	}()
	if _, err = tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err = tmp.Close(); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err = os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("move %s to %s: %w", tmp.Name(), path, err)
	}
	return nil
}
