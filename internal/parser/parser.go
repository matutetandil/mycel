// Package parser provides HCL configuration parsing for Mycel.
package parser

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclparse"
	"github.com/hashicorp/hcl/v2/hclsyntax"

	"github.com/matutetandil/mycel/v3/internal/aspect"
	"github.com/matutetandil/mycel/v3/internal/auth"
	"github.com/matutetandil/mycel/v3/internal/clientip"
	"github.com/matutetandil/mycel/v3/internal/connector"
	"github.com/matutetandil/mycel/v3/internal/flow"
	"github.com/matutetandil/mycel/v3/internal/functions"
	"github.com/matutetandil/mycel/v3/internal/mock"
	"github.com/matutetandil/mycel/v3/internal/plugin"
	"github.com/matutetandil/mycel/v3/internal/saga"
	"github.com/matutetandil/mycel/v3/internal/security"
	"github.com/matutetandil/mycel/v3/internal/statemachine"
	"github.com/matutetandil/mycel/v3/internal/transform"
	"github.com/matutetandil/mycel/v3/internal/validate"
	"github.com/matutetandil/mycel/v3/internal/validator"
	myhcl "github.com/matutetandil/mycel/v3/pkg/hcl"
	"github.com/matutetandil/mycel/v3/pkg/schema"
)

// Parser parses HCL configuration files.
type Parser interface {
	// Parse parses all HCL files in the given directory recursively.
	Parse(ctx context.Context, configDir string) (*Configuration, error)

	// ParseFile parses a single HCL file.
	ParseFile(ctx context.Context, path string) (*Configuration, error)
}

// Configuration holds all parsed configuration.
type Configuration struct {
	// UnsetEnv are env("NAME") calls with no default whose variable is not
	// set, from every block rather than only connectors. They resolve to an
	// empty string, so what follows is a service that starts wrong or refuses
	// to start naming something other than the variable.
	UnsetEnv []UnsetEnvVar

	// Constants are the values constants blocks declared, by name. They are
	// resolved when the configuration is read, and the runtime hands them to
	// CEL so that `constants.x` means the same thing in an expression as it
	// does in an HCL attribute.
	Constants map[string]interface{}

	// Connectors are all connector configurations.
	Connectors []*connector.Config

	// Flows are all flow configurations.
	Flows []*flow.Config

	// Types are all type schemas.
	Types []*validate.TypeSchema

	// Transforms are reusable transform configurations.
	Transforms []*transform.Config

	// NamedCaches are reusable cache configurations.
	NamedCaches []*flow.NamedCacheConfig

	// NamedDedupes are reusable dedupe configurations. Referenced from
	// flow-level dedupe blocks via `use = "dedupe.<name>"`.
	NamedDedupes []*flow.DedupeConfig

	// NamedRetries are reusable retry configurations. Referenced from
	// error_handling.retry blocks via `use = "retry.<name>"`.
	NamedRetries []*flow.RetryConfig

	// NamedLocks are reusable lock configurations. Referenced from
	// flow-level lock blocks via `use = "lock.<name>"`.
	NamedLocks []*flow.LockConfig

	// NamedSemaphores are reusable semaphore configurations. Referenced from
	// flow-level semaphore blocks via `use = "semaphore.<name>"`.
	NamedSemaphores []*flow.SemaphoreConfig

	// NamedSequenceGuards are reusable sequence_guard configurations.
	// Referenced from flow-level sequence_guard blocks via
	// `use = "sequence_guard.<name>"`.
	NamedSequenceGuards []*flow.SequenceGuardConfig

	// NamedCoordinates are reusable coordinate configurations. Referenced
	// from flow-level coordinate blocks via `use = "coordinate.<name>"`.
	NamedCoordinates []*flow.CoordinateConfig

	// NamedTransactions are reusable transaction configurations. Referenced
	// from `to { transaction { use = "transaction.<name>" } }`.
	NamedTransactions []*flow.TransactionConfig

	// NamedErrorHandlings are reusable error_handling configurations.
	// Referenced from flow-level error_handling blocks via
	// `use = "error_handling.<name>"`.
	NamedErrorHandlings []*flow.ErrorHandlingConfig

	// NamedAccepts are reusable accept gates. Referenced from flow-level
	// accept blocks via `use = "accept.<name>"`.
	NamedAccepts []*flow.AcceptConfig

	// NamedResponses are reusable response mappings. Referenced from
	// flow-level response blocks via `use = "response.<name>"`.
	NamedResponses []*flow.ResponseConfig

	// Aspects are cross-cutting concern configurations.
	Aspects []*aspect.Config

	// MockConfig is the mock system configuration.
	MockConfig *mock.Config

	// ServiceConfig is the global service configuration.
	ServiceConfig *ServiceConfig

	// Validators are custom validator configurations.
	Validators []*validator.Config

	// Functions are WASM function module configurations.
	Functions []*functions.Config

	// Plugins are plugin declarations for custom connectors/functions.
	Plugins []*plugin.PluginDeclaration

	// Auth is the authentication system configuration.
	Auth *auth.Config

	// Sagas are saga (distributed transaction) configurations.
	Sagas []*saga.Config

	// StateMachines are state machine configurations.
	StateMachines []*statemachine.Config

	// Security is the security configuration (sanitization, thresholds, WASM sanitizers).
	Security *security.Config

	// SourceFiles tracks which files each named item was defined in.
	// Key format: "type:name" (e.g., "connector:postgres", "flow:create_user").
	// Value is a slice because duplicates may exist (which ValidateUniqueNames catches).
	SourceFiles map[string][]string
}

// ServiceConfig holds global service configuration.
type ServiceConfig struct {
	Name      string
	Version   string
	AdminPort int // Port for standalone health/metrics server (default: 9090)
	// TrustedProxies are the proxies (addresses or CIDR ranges) whose
	// X-Forwarded-For and X-Real-IP headers are believed. Rate limiting and
	// auth both key on the client address this resolves; with none listed,
	// the client is the connection's own address.
	TrustedProxies []string
	// RequiredVersion is the Mycel versions this configuration needs
	// (">= 3.18, < 4"). It is enforced before the parse, in Parse and
	// ParseSources; it is kept here for what reports the configuration.
	RequiredVersion string
	RateLimit       *RateLimitConfig
	Workflow        *WorkflowConfig
}

// WorkflowConfig holds workflow persistence configuration.
type WorkflowConfig struct {
	// Storage is the connector name to use for workflow persistence (e.g., "postgres").
	Storage string
	// Table is the database table name (default: "mycel_workflows").
	Table string
	// AutoCreate creates the table automatically on startup (default: true).
	AutoCreate bool
	// API is the HTTP interface to running workflows. Absent when the
	// configuration does not ask for one, which is the default: the endpoints
	// wake a paused workflow with data the caller chooses and cancel one that
	// is running, so they are not something to get by leaving a block out.
	API *WorkflowAPIConfig
}

// WorkflowAPIConfig is the listener that serves the workflow endpoints.
//
// It has a port of its own rather than sharing the admin server, which carries
// health and metrics and is read-only and unauthenticated by design, and it
// does not start without something to check callers against.
type WorkflowAPIConfig struct {
	// Port to listen on (default: 9091).
	Port int
	// Host to bind to (default: every interface, as the admin server does).
	Host string
	// Auth is how callers are checked, in the same shape a connector's auth
	// block parses to — the same words and the same validators, rather than a
	// second vocabulary meaning the same thing. Required.
	Auth map[string]interface{}
}

// RateLimitConfig holds rate limiting configuration.
type RateLimitConfig struct {
	Enabled           bool
	RequestsPerSecond float64
	Burst             int
	KeyExtractor      string   // "ip", "header:X-API-Key", "query:api_key"
	ExcludePaths      []string // paths to exclude from rate limiting
	EnableHeaders     bool     // add X-RateLimit-* headers
	Storage           string   // cache connector name for distributed rate limiting (e.g., "redis_cache")
}

// NewConfiguration creates an empty configuration.
func NewConfiguration() *Configuration {
	return &Configuration{
		Connectors:          make([]*connector.Config, 0),
		Flows:               make([]*flow.Config, 0),
		Types:               make([]*validate.TypeSchema, 0),
		Transforms:          make([]*transform.Config, 0),
		NamedCaches:         make([]*flow.NamedCacheConfig, 0),
		NamedDedupes:        make([]*flow.DedupeConfig, 0),
		NamedRetries:        make([]*flow.RetryConfig, 0),
		NamedLocks:          make([]*flow.LockConfig, 0),
		NamedSemaphores:     make([]*flow.SemaphoreConfig, 0),
		NamedSequenceGuards: make([]*flow.SequenceGuardConfig, 0),
		NamedCoordinates:    make([]*flow.CoordinateConfig, 0),
		NamedTransactions:   make([]*flow.TransactionConfig, 0),
		NamedErrorHandlings: make([]*flow.ErrorHandlingConfig, 0),
		NamedAccepts:        make([]*flow.AcceptConfig, 0),
		NamedResponses:      make([]*flow.ResponseConfig, 0),
		Aspects:             make([]*aspect.Config, 0),
		Validators:          make([]*validator.Config, 0),
		Functions:           make([]*functions.Config, 0),
		Plugins:             make([]*plugin.PluginDeclaration, 0),
		Sagas:               make([]*saga.Config, 0),
		StateMachines:       make([]*statemachine.Config, 0),
		SourceFiles:         make(map[string][]string),
	}
}

// Merge merges another configuration into this one.
func (c *Configuration) Merge(other *Configuration) {
	c.UnsetEnv = append(c.UnsetEnv, other.UnsetEnv...)
	c.Connectors = append(c.Connectors, other.Connectors...)
	c.Flows = append(c.Flows, other.Flows...)
	c.Types = append(c.Types, other.Types...)
	c.Transforms = append(c.Transforms, other.Transforms...)
	c.NamedCaches = append(c.NamedCaches, other.NamedCaches...)
	c.NamedDedupes = append(c.NamedDedupes, other.NamedDedupes...)
	c.NamedRetries = append(c.NamedRetries, other.NamedRetries...)
	c.NamedLocks = append(c.NamedLocks, other.NamedLocks...)
	c.NamedSemaphores = append(c.NamedSemaphores, other.NamedSemaphores...)
	c.NamedSequenceGuards = append(c.NamedSequenceGuards, other.NamedSequenceGuards...)
	c.NamedCoordinates = append(c.NamedCoordinates, other.NamedCoordinates...)
	c.NamedTransactions = append(c.NamedTransactions, other.NamedTransactions...)
	c.NamedErrorHandlings = append(c.NamedErrorHandlings, other.NamedErrorHandlings...)
	c.NamedAccepts = append(c.NamedAccepts, other.NamedAccepts...)
	c.NamedResponses = append(c.NamedResponses, other.NamedResponses...)
	c.Aspects = append(c.Aspects, other.Aspects...)
	c.Validators = append(c.Validators, other.Validators...)
	c.Functions = append(c.Functions, other.Functions...)
	c.Plugins = append(c.Plugins, other.Plugins...)
	c.Sagas = append(c.Sagas, other.Sagas...)
	c.StateMachines = append(c.StateMachines, other.StateMachines...)
	if other.ServiceConfig != nil {
		// Field by field, not wholesale.
		//
		// A second `service` block replaced the first entirely, so a project
		// that put `service { admin_port = … }` in one file and
		// `service { name, version, workflow { … } }` in another — which the
		// documentation invites, since every .mycel file is merged and the
		// names are for the reader's benefit — ended up with a service that
		// had no name, no version and no workflow engine. Nothing said so; the
		// workflow endpoints simply were not there.
		c.ServiceConfig = mergeServiceConfig(c.ServiceConfig, other.ServiceConfig)
	}
	if other.MockConfig != nil {
		c.MockConfig = other.MockConfig
	}
	if other.Auth != nil {
		c.Auth = other.Auth
	}
	if other.Security != nil {
		c.Security = other.Security
	}
	for k, v := range other.SourceFiles {
		c.SourceFiles[k] = append(c.SourceFiles[k], v...)
	}
}

// ValidateTransactionTargets verifies that every flow whose `to` block uses a
// transaction references a connector of type "database". The transaction
// primitive pins a SQL connection and opens a BEGIN/COMMIT, so it only makes
// sense for database connectors.
func (c *Configuration) ValidateTransactionTargets() error {
	typeByName := make(map[string]string, len(c.Connectors))
	for _, conn := range c.Connectors {
		typeByName[conn.Name] = conn.Type
	}
	for _, f := range c.Flows {
		if f.To == nil || f.To.Transaction == nil {
			continue
		}
		connType, known := typeByName[f.To.Connector]
		if !known {
			return fmt.Errorf("flow %q: transaction references unknown connector %q", f.Name, f.To.Connector)
		}
		if connType != "database" {
			return fmt.Errorf("flow %q: transaction requires a database connector, but %q is of type %q", f.Name, f.To.Connector, connType)
		}
	}
	return nil
}

// ValidateUniqueNames checks that no two items of the same type share a name.
// Returns an error if duplicates are found, with file paths for both definitions.
func (c *Configuration) ValidateUniqueNames() error {
	// Check each category using the SourceFiles map which tracks all files per key
	type uniqueNameCategory struct {
		itemType string
		key      func() []string // returns keys like "connector:name"
	}
	categories := []uniqueNameCategory{
		{"connector", func() []string {
			keys := make([]string, len(c.Connectors))
			for i, conn := range c.Connectors {
				keys[i] = "connector:" + conn.Name
			}
			return keys
		}},
		{"flow", func() []string {
			keys := make([]string, len(c.Flows))
			for i, f := range c.Flows {
				keys[i] = "flow:" + f.Name
			}
			return keys
		}},
		{"type", func() []string {
			keys := make([]string, len(c.Types))
			for i, t := range c.Types {
				keys[i] = "type:" + t.Name
			}
			return keys
		}},
		{"transform", func() []string {
			keys := make([]string, len(c.Transforms))
			for i, tr := range c.Transforms {
				keys[i] = "transform:" + tr.Name
			}
			return keys
		}},
		{"aspect", func() []string {
			keys := make([]string, len(c.Aspects))
			for i, a := range c.Aspects {
				keys[i] = "aspect:" + a.Name
			}
			return keys
		}},
		{"validator", func() []string {
			keys := make([]string, len(c.Validators))
			for i, v := range c.Validators {
				keys[i] = "validator:" + v.Name
			}
			return keys
		}},
	}

	// Reusable inline blocks (dedupe, retry, lock, ...) contribute their
	// uniqueness categories from the registry — no per-kind code here.
	for _, k := range reusableKinds {
		k := k
		categories = append(categories, uniqueNameCategory{k.typeName, func() []string {
			return k.uniqueKeys(c)
		}})
	}

	for _, cat := range categories {
		seen := make(map[string]bool)
		for _, key := range cat.key() {
			name := key[len(cat.itemType)+1:] // strip "type:" prefix
			if seen[name] {
				files := c.SourceFiles[key]
				first := "(unknown)"
				second := "(unknown)"
				if len(files) >= 2 {
					first = files[0]
					second = files[1]
				} else if len(files) == 1 {
					first = files[0]
					second = files[0]
				}
				return fmt.Errorf("duplicate %s name %q: defined in %s and %s", cat.itemType, name, first, second)
			}
			seen[name] = true
		}
	}

	return nil
}

// HCLParser implements Parser using hashicorp/hcl/v2.
type HCLParser struct {
	hclParser *hclparse.Parser
	evalCtx   *hcl.EvalContext
	constants *Constants
	registry  *schema.Registry
}

// NewHCLParser creates a new HCL parser.
func NewHCLParser() *HCLParser {
	return &HCLParser{
		hclParser: hclparse.NewParser(),
		evalCtx:   newEvalContext(),
	}
}

// NewHCLParserWithRegistry creates a new HCL parser with a schema registry.
// The registry provides connector-specific schemas for validation.
func NewHCLParserWithRegistry(reg *schema.Registry) *HCLParser {
	return &HCLParser{
		hclParser: hclparse.NewParser(),
		evalCtx:   newEvalContext(),
		registry:  reg,
	}
}

// newEvalContext creates the HCL evaluation context with custom functions.
func newEvalContext() *hcl.EvalContext {
	return &hcl.EvalContext{
		Functions: myhcl.Functions(),
	}
}

// isMycelFile returns true if the filename has the .mycel extension.
func isMycelFile(name string) bool {
	return strings.HasSuffix(name, ".mycel")
}

// isPluginManifest returns true if the file is a plugin manifest (parsed by the
// plugin loader, not the main parser). A manifest has a top-level `plugin` block
// WITHOUT a label and a `provides` block — unlike config declarations which use
// `plugin "name" { source = "..." }` with a label.
func isPluginManifest(path string) bool {
	parser := hclparse.NewParser()
	file, diags := parser.ParseHCLFile(path)
	if diags.HasErrors() {
		return false
	}

	// Use a permissive schema that accepts plugin blocks with 0 labels.
	schema := &hcl.BodySchema{
		Blocks: []hcl.BlockHeaderSchema{
			{Type: "plugin"},   // no labels required
			{Type: "provides"}, // only exists in manifests
		},
	}

	content, diags := file.Body.Content(schema)
	if diags.HasErrors() {
		return false
	}

	hasUnlabeledPlugin := false
	hasProvides := false
	for _, block := range content.Blocks {
		if block.Type == "plugin" && len(block.Labels) == 0 {
			hasUnlabeledPlugin = true
		}
		if block.Type == "provides" {
			hasProvides = true
		}
	}

	return hasUnlabeledPlugin && hasProvides
}

// Parse parses all HCL files in the given directory recursively.
func (p *HCLParser) Parse(ctx context.Context, configDir string) (*Configuration, error) {
	config := NewConfiguration()

	// The binary this configuration asks for, before anything else: a
	// configuration written for a newer release would otherwise fail on the
	// first attribute that release added, with an error that does not say
	// the binary is the problem.
	paths, err := mycelFilesIn(configDir)
	if err != nil {
		return nil, err
	}
	if err := checkRequiredVersionSources(paths, os.ReadFile); err != nil {
		return nil, err
	}

	// The constants first, out of every file, before anything that might use
	// one is evaluated. A file may refer to a constant another file declares,
	// and nothing else in Mycel depends on the order files are walked in.
	if err := p.readConstants(configDir); err != nil {
		return nil, err
	}
	config.Constants = p.constants.Go

	// Walk directory and find all .mycel files
	err = filepath.Walk(configDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		// Skip the plugin cache directory (managed by Mycel, not user config).
		if info.IsDir() && info.Name() == "mycel_plugins" {
			return filepath.SkipDir
		}

		// Skip non-Mycel files
		if info.IsDir() || !isMycelFile(info.Name()) {
			return nil
		}

		// Skip plugin manifest files — these are parsed by the plugin loader.
		// A manifest is identified by having a top-level `plugin` block without
		// a label (e.g. `plugin { name = "..." }`), unlike config declarations
		// which use `plugin "name" { source = "..." }`.
		if isPluginManifest(path) {
			return nil
		}

		// Parse the file
		fileConfig, err := p.ParseFile(ctx, path)
		if err != nil {
			return fmt.Errorf("failed to parse %s: %w", path, err)
		}

		config.Merge(fileConfig)
		return nil
	})

	if err != nil {
		return nil, err
	}

	// Validate that no two items of the same type share a name
	if err := config.ValidateUniqueNames(); err != nil {
		return nil, err
	}

	// Resolve reusable-block references (e.g. flow.dedupe.use → named dedupe).
	// Validation of the reference (target exists) and the merge happen in one
	// pass; after this, runtime sees fully self-contained blocks regardless
	// of whether they were declared inline or referenced.
	if err := config.ResolveReferences(); err != nil {
		return nil, err
	}

	// Validate that transaction writes target a database connector
	if err := config.ValidateTransactionTargets(); err != nil {
		return nil, err
	}

	return config, nil
}

// ParseFile parses a single HCL file.
func (p *HCLParser) ParseFile(ctx context.Context, path string) (*Configuration, error) {
	src, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("HCL parse error: %s", err)
	}
	return p.parseSource(ctx, path, src)
}

// parseSource parses one file's text. The path names the file in every
// diagnostic and is recorded as the source of what it declares; the text is
// what is parsed, which is how an editor's unsaved buffer gets the same
// treatment as the file on disk.
func (p *HCLParser) parseSource(ctx context.Context, path string, src []byte) (*Configuration, error) {
	rememberSource(path, src)
	file, diags := hclsyntax.ParseConfig(src, path, hcl.Pos{Line: 1, Column: 1})
	if diags.HasErrors() {
		return nil, fmt.Errorf("HCL parse error: %s", diags.Error())
	}

	// A file parsed on its own carries its own constants. Parse() has already
	// read every file's by the time it gets here, and reading them twice is
	// refused as a duplicate — so this only runs when nothing has.
	if p.constants == nil {
		p.constants = newConstants()
		if err := collectConstants(p.constants, file.Body, p.evalCtx, path); err != nil {
			return nil, err
		}
		p.applyConstants()
	}

	config := NewConfiguration()
	config.Constants = p.constants.Go

	// Decode the body into our schema
	content, diags := file.Body.Content(rootSchema())
	if diags.HasErrors() {
		return nil, fmt.Errorf("HCL content error: %s", diags.Error())
	}

	// Process each block type
	for _, block := range content.Blocks {
		// Every block reads env() the same way, so every block is walked for
		// the calls that resolve to nothing. Connectors keep their own copy as
		// well, which is what lets a failed registration name the variable
		// behind it.
		config.UnsetEnv = append(config.UnsetEnv, CollectUnsetEnv(describeBlock(block), block.Body)...)

		// Reusable inline blocks (dedupe, retry, lock, ...) are dispatched
		// through the registry so this loop never grows per kind.
		if kind, ok := reusableKindByName[block.Type]; ok {
			if err := kind.parseRegister(p, block, config, path); err != nil {
				return nil, err
			}
			continue
		}

		switch block.Type {
		case "connector":
			conn, err := parseConnectorBlock(block, p.evalCtx)
			if err != nil {
				return nil, fmt.Errorf("connector%s parse error: %w", labelOf(block), err)
			}
			config.Connectors = append(config.Connectors, conn)
			config.SourceFiles["connector:"+conn.Name] = append(config.SourceFiles["connector:"+conn.Name], path)

		case "flow":
			f, err := parseFlowBlock(block, p.evalCtx)
			if err != nil {
				return nil, fmt.Errorf("flow%s parse error: %w", labelOf(block), err)
			}
			f.SourceFile = path
			config.Flows = append(config.Flows, f)
			config.SourceFiles["flow:"+f.Name] = append(config.SourceFiles["flow:"+f.Name], path)

		case "type":
			t, err := parseTypeBlock(block, p.evalCtx)
			if err != nil {
				return nil, fmt.Errorf("type%s parse error: %w", labelOf(block), err)
			}
			config.Types = append(config.Types, t)
			config.SourceFiles["type:"+t.Name] = append(config.SourceFiles["type:"+t.Name], path)

		case "transform":
			tr, err := parseNamedTransformBlock(block, p.evalCtx)
			if err != nil {
				return nil, fmt.Errorf("transform%s parse error: %w", labelOf(block), err)
			}
			config.Transforms = append(config.Transforms, tr)
			config.SourceFiles["transform:"+tr.Name] = append(config.SourceFiles["transform:"+tr.Name], path)

		case "cache":
			cache, err := parseNamedCacheBlock(block, p.evalCtx)
			if err != nil {
				return nil, fmt.Errorf("cache%s parse error: %w", labelOf(block), err)
			}
			config.NamedCaches = append(config.NamedCaches, cache)

		case "aspect":
			asp, err := parseAspectBlock(block, p.evalCtx)
			if err != nil {
				return nil, fmt.Errorf("aspect%s parse error: %w", labelOf(block), err)
			}
			config.Aspects = append(config.Aspects, asp)
			config.SourceFiles["aspect:"+asp.Name] = append(config.SourceFiles["aspect:"+asp.Name], path)

		case "service":
			svc, err := parseServiceBlock(block, p.evalCtx)
			if err != nil {
				return nil, fmt.Errorf("service parse error: %w", err)
			}
			config.ServiceConfig = svc

		case "mocks":
			mockCfg, err := parseMockConfig(block)
			if err != nil {
				return nil, fmt.Errorf("mocks parse error: %w", err)
			}
			config.MockConfig = mockCfg

		case "validator":
			v, err := parseValidatorBlock(block, p.evalCtx)
			if err != nil {
				return nil, fmt.Errorf("validator%s parse error: %w", labelOf(block), err)
			}
			config.Validators = append(config.Validators, v)
			config.SourceFiles["validator:"+v.Name] = append(config.SourceFiles["validator:"+v.Name], path)

		case "functions":
			fn, err := parseFunctionsBlock(block, p.evalCtx)
			if err != nil {
				return nil, fmt.Errorf("functions parse error: %w", err)
			}
			config.Functions = append(config.Functions, fn)

		case "plugin":
			pl, err := parsePluginBlock(block, p.evalCtx)
			if err != nil {
				return nil, fmt.Errorf("plugin parse error: %w", err)
			}
			config.Plugins = append(config.Plugins, pl)

		case "auth":
			authCfg, err := p.parseAuthBlock(block)
			if err != nil {
				return nil, fmt.Errorf("auth parse error: %w", err)
			}
			config.Auth = authCfg

		case "saga":
			s, err := parseSagaBlock(block, p.evalCtx)
			if err != nil {
				return nil, fmt.Errorf("saga%s parse error: %w", labelOf(block), err)
			}
			config.Sagas = append(config.Sagas, s)

		case "state_machine":
			sm, err := parseStateMachineBlock(block, p.evalCtx)
			if err != nil {
				return nil, fmt.Errorf("state_machine%s parse error: %w", labelOf(block), err)
			}
			config.StateMachines = append(config.StateMachines, sm)

		case "security":
			sec, err := parseSecurityBlock(block, p.evalCtx)
			if err != nil {
				return nil, fmt.Errorf("security parse error: %w", err)
			}
			config.Security = sec
		}
	}

	return config, nil
}

// labelOf renders a block's first label as ` "name"`, so a parse error reads
// `flow "orders" parse error: ...` and names the block at fault — which is
// what lets an editor put the finding on that block rather than on the file.
func labelOf(block *hcl.Block) string {
	if len(block.Labels) == 0 {
		return ""
	}
	return fmt.Sprintf(" %q", block.Labels[0])
}

// rootSchema returns the top-level HCL schema. The reusable inline blocks
// (dedupe, retry, lock, ...) are appended from the reusableKinds registry so a
// new kind needs no edit here.
func rootSchema() *hcl.BodySchema {
	schema := &hcl.BodySchema{
		Blocks: []hcl.BlockHeaderSchema{
			{Type: "connector", LabelNames: []string{"name"}},
			{Type: "flow", LabelNames: []string{"name"}},
			{Type: "type", LabelNames: []string{"name"}},
			{Type: "transform", LabelNames: []string{"name"}},
			{Type: "cache", LabelNames: []string{"name"}},
			{Type: "aspect", LabelNames: []string{"name"}},
			{Type: "validator", LabelNames: []string{"name"}},
			{Type: "functions", LabelNames: []string{"name"}},
			{Type: "plugin", LabelNames: []string{"name"}},
			{Type: "saga", LabelNames: []string{"name"}},
			{Type: "state_machine", LabelNames: []string{"name"}},
			{Type: "constants"},
			{Type: "service"},
			{Type: "mocks"},
			{Type: "auth"},
			{Type: "security"},
		},
	}
	for _, k := range reusableKinds {
		schema.Blocks = append(schema.Blocks, hcl.BlockHeaderSchema{
			Type:       k.typeName,
			LabelNames: []string{"name"},
		})
	}
	return schema
}

// mergeServiceConfig folds a later service block into an earlier one: what it
// sets wins, what it leaves alone is kept.
func mergeServiceConfig(base, overlay *ServiceConfig) *ServiceConfig {
	if base == nil {
		return overlay
	}
	if overlay == nil {
		return base
	}

	merged := *base
	if overlay.Name != "" {
		merged.Name = overlay.Name
	}
	if overlay.Version != "" {
		merged.Version = overlay.Version
	}
	if overlay.AdminPort != 0 {
		merged.AdminPort = overlay.AdminPort
	}
	if overlay.TrustedProxies != nil {
		merged.TrustedProxies = overlay.TrustedProxies
	}
	// Every file's requirement holds, so the merged one is all of them.
	if overlay.RequiredVersion != "" && overlay.RequiredVersion != merged.RequiredVersion {
		if merged.RequiredVersion == "" {
			merged.RequiredVersion = overlay.RequiredVersion
		} else {
			merged.RequiredVersion += ", " + overlay.RequiredVersion
		}
	}
	if overlay.RateLimit != nil {
		merged.RateLimit = overlay.RateLimit
	}
	if overlay.Workflow != nil {
		merged.Workflow = overlay.Workflow
	}
	return &merged
}

// parseServiceBlock parses a service block.
func parseServiceBlock(block *hcl.Block, ctx *hcl.EvalContext) (*ServiceConfig, error) {
	schema := &hcl.BodySchema{
		Attributes: []hcl.AttributeSchema{
			{Name: "name"},
			{Name: "version"},
			{Name: "admin_port"},
			{Name: "trusted_proxies"},
			{Name: "required_version"},
		},
		Blocks: []hcl.BlockHeaderSchema{
			{Type: "rate_limit"},
			{Type: "workflow"},
		},
	}

	content, diags := block.Body.Content(schema)
	if diags.HasErrors() {
		return nil, fmt.Errorf("service block error: %s", diags.Error())
	}

	svc := &ServiceConfig{}

	if attr, ok := content.Attributes["name"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("service name error: %s", diags.Error())
		}
		svc.Name = stringOrEmpty(val)
	}

	if attr, ok := content.Attributes["version"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("service version error: %s", diags.Error())
		}
		svc.Version = stringOrEmpty(val)
	}

	if attr, ok := content.Attributes["admin_port"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("service admin_port error: %s", diags.Error())
		}
		port, err := coerceInt(val)
		if err != nil {
			return nil, fmt.Errorf("service admin_port error: %s", err)
		}
		svc.AdminPort = port
	}

	if attr, ok := content.Attributes["trusted_proxies"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("service trusted_proxies error: %s", diags.Error())
		}
		if !val.CanIterateElements() {
			return nil, fmt.Errorf("service trusted_proxies must be a list of addresses or CIDR ranges")
		}
		proxies := []string{}
		for _, v := range val.AsValueSlice() {
			proxies = append(proxies, stringOrEmpty(v))
		}
		if err := clientip.Validate(proxies); err != nil {
			return nil, fmt.Errorf("service %w", err)
		}
		svc.TrustedProxies = proxies
	}

	if attr, ok := content.Attributes["required_version"]; ok {
		rv, err := parseRequiredVersion(attr.Expr, fmt.Sprintf("%s:%d", attr.Range.Filename, attr.Range.Start.Line))
		if err != nil {
			return nil, err
		}
		svc.RequiredVersion = rv.constraint
	}

	// Parse nested blocks
	for _, b := range content.Blocks {
		switch b.Type {
		case "rate_limit":
			rl, err := parseRateLimitBlock(b, ctx)
			if err != nil {
				return nil, fmt.Errorf("rate_limit block error: %w", err)
			}
			svc.RateLimit = rl
		case "workflow":
			wf, err := parseWorkflowBlock(b, ctx)
			if err != nil {
				return nil, fmt.Errorf("workflow block error: %w", err)
			}
			svc.Workflow = wf
		}
	}

	// The admin port carries health and metrics: read-only, unauthenticated,
	// and scraped. The workflow endpoints were mounted there once and putting
	// them back by hand is the thing their own listener exists to undo.
	if svc.Workflow != nil && svc.Workflow.API != nil {
		adminPort := svc.AdminPort
		if adminPort == 0 {
			adminPort = 9090
		}
		if svc.Workflow.API.Port == adminPort {
			return nil, fmt.Errorf(
				"workflow api port %d is the admin port: the admin server carries health and metrics and is read-only, while these endpoints wake and cancel workflows, so they listen separately",
				svc.Workflow.API.Port)
		}
	}

	return svc, nil
}

// parseRateLimitBlock parses a rate_limit block.
func parseRateLimitBlock(block *hcl.Block, ctx *hcl.EvalContext) (*RateLimitConfig, error) {
	schema := &hcl.BodySchema{
		Attributes: []hcl.AttributeSchema{
			{Name: "enabled"},
			{Name: "requests_per_second"},
			{Name: "burst"},
			{Name: "key_extractor"},
			{Name: "exclude_paths"},
			{Name: "enable_headers"},
			{Name: "storage"},
		},
	}

	content, diags := block.Body.Content(schema)
	if diags.HasErrors() {
		return nil, fmt.Errorf("rate_limit block error: %s", diags.Error())
	}

	// Defaults
	rl := &RateLimitConfig{
		Enabled:           true,
		RequestsPerSecond: 100,
		Burst:             200,
		KeyExtractor:      "ip",
		EnableHeaders:     true,
		ExcludePaths:      []string{"/health", "/health/live", "/health/ready", "/metrics"},
	}

	if attr, ok := content.Attributes["enabled"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("enabled error: %s", diags.Error())
		}
		rl.Enabled = boolOrFalse(val)
	}

	if attr, ok := content.Attributes["requests_per_second"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("requests_per_second error: %s", diags.Error())
		}
		rps, err := coerceFloat(val)
		if err != nil {
			return nil, fmt.Errorf("requests_per_second error: %s", err)
		}
		rl.RequestsPerSecond = rps
	}

	if attr, ok := content.Attributes["burst"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("burst error: %s", diags.Error())
		}
		burst, err := coerceInt(val)
		if err != nil {
			return nil, fmt.Errorf("burst error: %s", err)
		}
		rl.Burst = burst
	}

	if attr, ok := content.Attributes["key_extractor"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("key_extractor error: %s", diags.Error())
		}
		rl.KeyExtractor = stringOrEmpty(val)
	}

	if attr, ok := content.Attributes["exclude_paths"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("exclude_paths error: %s", diags.Error())
		}
		paths := []string{}
		for _, v := range val.AsValueSlice() {
			paths = append(paths, stringOrEmpty(v))
		}
		rl.ExcludePaths = paths
	}

	if attr, ok := content.Attributes["enable_headers"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("enable_headers error: %s", diags.Error())
		}
		rl.EnableHeaders = boolOrFalse(val)
	}

	if attr, ok := content.Attributes["storage"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("storage error: %s", diags.Error())
		}
		rl.Storage = stringOrEmpty(val)
	}

	return rl, nil
}

// parseWorkflowBlock parses a workflow block inside the service block.
func parseWorkflowBlock(block *hcl.Block, ctx *hcl.EvalContext) (*WorkflowConfig, error) {
	schema := &hcl.BodySchema{
		Attributes: []hcl.AttributeSchema{
			{Name: "storage", Required: true},
			{Name: "table"},
			{Name: "auto_create"},
		},
		Blocks: []hcl.BlockHeaderSchema{
			{Type: "api"},
		},
	}

	content, diags := block.Body.Content(schema)
	if diags.HasErrors() {
		return nil, fmt.Errorf("workflow block error: %s", diags.Error())
	}

	wf := &WorkflowConfig{
		Table:      "mycel_workflows",
		AutoCreate: true,
	}

	if attr, ok := content.Attributes["storage"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("workflow storage error: %s", diags.Error())
		}
		ref := stringOrEmpty(val)
		if strings.HasPrefix(ref, "connector.") {
			ref = strings.TrimPrefix(ref, "connector.")
		}
		wf.Storage = ref
	}

	if attr, ok := content.Attributes["table"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if !diags.HasErrors() {
			wf.Table = stringOrEmpty(val)
		}
	}

	if attr, ok := content.Attributes["auto_create"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if !diags.HasErrors() {
			wf.AutoCreate = boolOrFalse(val)
		}
	}

	for _, nested := range content.Blocks {
		if nested.Type != "api" {
			continue
		}
		api, err := parseWorkflowAPIBlock(nested, ctx)
		if err != nil {
			return nil, err
		}
		wf.API = api
	}

	return wf, nil
}

// parseWorkflowAPIBlock reads the listener that serves the workflow endpoints.
//
// Every rule here is a refusal, because the endpoints behind it wake a paused
// workflow with data the caller chooses and cancel one that is running: no
// auth block, an auth block that accepts anything, or a port shared with the
// admin server are all mistakes worth catching in mycel validate rather than
// finding out about afterwards.
func parseWorkflowAPIBlock(block *hcl.Block, ctx *hcl.EvalContext) (*WorkflowAPIConfig, error) {
	schema := &hcl.BodySchema{
		Attributes: []hcl.AttributeSchema{
			{Name: "port"},
			{Name: "host"},
		},
		Blocks: []hcl.BlockHeaderSchema{
			{Type: "auth"},
		},
	}

	content, diags := block.Body.Content(schema)
	if diags.HasErrors() {
		return nil, fmt.Errorf("workflow api block error: %s", diags.Error())
	}

	api := &WorkflowAPIConfig{Port: 9091}

	if attr, ok := content.Attributes["port"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("workflow api port error: %s", diags.Error())
		}
		port, err := coerceInt(val)
		if err != nil {
			return nil, fmt.Errorf("workflow api port error: %s", err)
		}
		api.Port = port
	}

	if attr, ok := content.Attributes["host"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("workflow api host error: %s", diags.Error())
		}
		api.Host = stringOrEmpty(val)
	}

	for _, nested := range content.Blocks {
		if nested.Type != "auth" {
			continue
		}
		auth, err := parseAuthBlock(nested, ctx)
		if err != nil {
			return nil, fmt.Errorf("workflow api auth block error: %w", err)
		}
		api.Auth = auth
		if err := checkWorkflowAPIAuth(auth); err != nil {
			return nil, err
		}
	}

	if api.Auth == nil {
		return nil, fmt.Errorf("workflow api requires an auth block: these endpoints wake and cancel running workflows, so they are not served without something to check callers against")
	}

	return api, nil
}

// checkWorkflowAPIAuth refuses an auth block that would let everybody through.
//
// A block naming no way of checking, or one naming api_key with no keys, reads
// as though it were configured and accepts anyone — which behind endpoints that
// wake and cancel workflows is the mistake worth catching in mycel validate.
func checkWorkflowAPIAuth(auth map[string]interface{}) error {
	kind, _ := auth["type"].(string)
	switch strings.ToLower(kind) {
	case "api_key":
		if keys, ok := auth["keys"]; !ok || emptyValue(keys) {
			if _, hasValidate := auth["validate"]; !hasValidate {
				return fmt.Errorf("workflow api auth of type %q needs keys or a validate block: an auth block with nothing to check against accepts everyone", kind)
			}
		}
	case "basic":
		if users, ok := auth["users"].(map[string]interface{}); !ok || len(users) == 0 {
			return fmt.Errorf("workflow api auth of type %q needs users", kind)
		}
	case "jwt":
		secret, _ := auth["secret"].(string)
		jwksURL, _ := auth["jwks_url"].(string)
		if secret == "" && jwksURL == "" {
			return fmt.Errorf("workflow api auth of type %q needs a secret or a jwks_url to check tokens against", kind)
		}
	case "":
		return fmt.Errorf("workflow api auth needs a type: one of jwt, api_key, basic")
	default:
		return fmt.Errorf("workflow api auth type %q is not one of: jwt, api_key, basic", kind)
	}
	return nil
}

// emptyValue reports whether a parsed list holds nothing.
func emptyValue(v interface{}) bool {
	switch list := v.(type) {
	case []interface{}:
		return len(list) == 0
	case []string:
		return len(list) == 0
	case string:
		return list == ""
	case nil:
		return true
	}
	return false
}
