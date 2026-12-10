package product

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"

	"github.com/aiproxer/aiproxer/connector-support/acp"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/modelinventory"
)

// ID is the reserved plugin identifier for the CodeBuddy CLI ACP backend.
const ID = "codebuddycliacp"

// ErrUnknownModel is returned when a route model is not a known native id or
// mapped canonical identity from the discovered inventory.
var ErrUnknownModel = errors.New("codebuddycliacp: unknown model")

// vendorPrefix is the model prefix for CodeBuddy CLI models.
const vendorPrefix = "codebuddy"

// effortConfigID is CodeBuddy's advertised reasoning-effort select option.
const effortConfigID = "thought_level"

// Config configures the CodeBuddy CLI ACP backend. The shared
// acp.ConnectorConfig embeds the local-agent fields common to every ACP CLI
// connector; CodeBuddy-specific fields stay directly on Config.
type Config struct {
	acp.ConnectorConfig
	// AutoAccept selects an offered allow_once permission for each request.
	// It never creates a durable allow_always grant.
	AutoAccept bool
	// ExeCache is instance-owned LookPath cache. When nil, New allocates one.
	ExeCache *acp.ExecutableCache
	// Inventory overrides the live ACP discovery provider (tests).
	Inventory modelinventory.Provider
}

// codebuddySpec implements acp.SubprocessConnectorSpec for the CodeBuddy CLI.
type codebuddySpec struct {
	cfg Config
	// index is the connector-owned allowlist from the last successful ACP
	// inventory. The executable plugin boundary has no host-to-plugin
	// AcceptInventory callback, so LoadModels publishes here directly.
	index       *acp.ModelIndex
	discovered  atomic.Bool
	exe         string
	prefixSlash string

	capsMu       sync.RWMutex
	reasoning    map[string]bool
	defaultModel string
}

func (s *codebuddySpec) VendorID() string                { return ID }
func (s *codebuddySpec) VendorPrefix() string            { return vendorPrefix }
func (s *codebuddySpec) RequiresExplicitWorkspace() bool { return true }

// BuildCommand returns the subprocess command for one CodeBuddy ACP turn.
// Model IDs, workspace paths and arguments are passed as argv elements, never
// as shell syntax. The --model value is the exact advertised native id.
func (s *codebuddySpec) BuildCommand(model string, workspace string) ([]string, string, []string, error) {
	model = strings.TrimSpace(model)
	if s == nil {
		return nil, "", nil, ErrUnknownModel
	}
	if model == "" || strings.HasPrefix(model, "-") {
		return nil, "", nil, ErrUnknownModel
	}
	if s.exe == "" {
		return nil, "", nil, fmt.Errorf("codebuddycliacp: executable not resolved")
	}
	return s.command(workspace, "--acp", "--model", model)
}

// BuildInventoryCommand returns the discovery command. It omits --model so the
// account's current default is reported instead of assuming one.
func (s *codebuddySpec) BuildInventoryCommand(workspace string) ([]string, string, []string, error) {
	if s == nil || s.exe == "" {
		return nil, "", nil, fmt.Errorf("codebuddycliacp: executable not resolved")
	}
	return s.command(workspace, "--acp")
}

// HandshakeProfile returns the CodeBuddy handshake configuration. The CLI is
// expected to be pre-authenticated by the operator, so no authenticate RPC is
// sent. AIProxer does not advertise client filesystem or terminal delegation.
func (s *codebuddySpec) HandshakeProfile() acp.HandshakeProfile {
	return acp.HandshakeProfile{
		ProtocolVersion:          1,
		SkipAuthenticate:         true,
		SessionNewCwd:            s.cfg.DefaultWorkspace,
		SessionNewMCPServers:     jsoncodec.RawMessage(`[]`),
		ClientCapabilities:       jsoncodec.RawMessage(`{"fs":{"readTextFile":false,"writeTextFile":false},"terminal":false}`),
		ClientInfo:               jsoncodec.RawMessage(`{"name":"aiproxer","version":"dev"}`),
		ValidateInitializeResult: validateInitialize,
	}
}

func validateInitialize(result jsoncodec.RawMessage) error {
	var init struct {
		ProtocolVersion   int
		AgentCapabilities struct {
			MultitaskSupport bool
		}
	}
	if err := jsoncodec.Unmarshal(result, &init); err != nil || init.ProtocolVersion != 1 {
		return errors.New("codebuddycliacp: CLI did not negotiate ACP v1")
	}
	if init.AgentCapabilities.MultitaskSupport {
		return errors.New("codebuddycliacp: CLI advertised background multitasking despite disabling it")
	}
	return nil
}

// CancelProfile returns the standard ACP cancellation notification only. No
// undocumented stop/end method is attempted.
func (s *codebuddySpec) CancelProfile() acp.CancelProfile {
	return acp.CancelProfile{Methods: []string{"session/cancel"}}
}

// ServerRequestHandler returns the headless permission policy.
func (s *codebuddySpec) ServerRequestHandler() acp.ServerRequestHandler {
	return &codebuddyServerRequestHandler{autoAccept: s.cfg.AutoAccept}
}

// TransportOptions refuses requests that arrive outside an active turn.
func (s *codebuddySpec) TransportOptions() acp.TransportOptions {
	return acp.TransportOptions{RefuseOutOfTurnRequests: true}
}

// RuntimeIdentity keys the runtime pool by the host's authoritative
// conversation identity; an unidentified request gets its own runtime.
func (s *codebuddySpec) RuntimeIdentity(call *aipapi.Call) string {
	return acp.CallRuntimeIdentity(call)
}

// RequireTerminalPromptResponse opts into correlated terminal completion.
func (s *codebuddySpec) RequireTerminalPromptResponse() bool { return true }

// SuppressContextOccupancyUsage keeps usage_update context occupancy out of
// the provider-billable usage plane. CodeBuddy reports context occupancy, not
// per-turn inference tokens, in that field.
func (s *codebuddySpec) SuppressContextOccupancyUsage() bool { return true }

// EffortConfigID returns CodeBuddy's advertised reasoning-effort option id.
func (s *codebuddySpec) EffortConfigID() string { return effortConfigID }

// InitialSessionOptions selects the exact model through the advertised
// session option instead of trusting the CLI flag alone.
func (s *codebuddySpec) InitialSessionOptions(model string) map[string]string {
	return map[string]string{"model": model}
}

// ResolveModel maps a canonical/route identity to the exact native model id.
// Unknown identities resolve to "" so Open rejects them instead of
// substituting another model.
func (s *codebuddySpec) ResolveModel(effectiveModel string) string {
	native, err := s.resolveNativeModel(effectiveModel)
	if err != nil {
		return ""
	}
	return native
}

func (s *codebuddySpec) resolveNativeModel(effective string) (string, error) {
	if s == nil {
		return "", ErrUnknownModel
	}
	s.capsMu.RLock()
	fallback := s.defaultModel
	s.capsMu.RUnlock()
	identity := acp.ResolveVendorModel(vendorPrefix, s.cfg.Model, fallback, effective)
	if identity == "" {
		return "", ErrUnknownModel
	}
	prefix := s.prefixSlash
	if prefix == "" {
		prefix = vendorPrefix + "/"
	}
	if native, ok := s.index.NativeForCanonical(prefix + identity); ok {
		return native, nil
	}
	if native, ok := s.index.NativeForCanonical(identity); ok {
		return native, nil
	}
	if s.index.IsKnownNative(identity) {
		return identity, nil
	}
	if !s.discovered.Load() {
		// No successful discovery has run yet. The operator-supplied identity
		// is sent verbatim; the CLI remains the authority on validity.
		return identity, nil
	}
	return "", fmt.Errorf("%w: %q", ErrUnknownModel, identity)
}

// publishInventory replaces the connector-owned allowlist after a successful
// ACP enumeration and records the per-model capability hints.
func (s *codebuddySpec) publishInventory(models []modelinventory.Model, reasoning map[string]bool) {
	s.index.Replace(models)
	s.capsMu.Lock()
	s.reasoning = reasoning
	s.defaultModel = ""
	for _, model := range models {
		if model.IsDefault {
			s.defaultModel = model.NativeID
			break
		}
	}
	s.capsMu.Unlock()
	s.discovered.Store(true)
}

func (s *codebuddySpec) SupportsReasoning(native string) bool {
	if s == nil {
		return false
	}
	s.capsMu.RLock()
	defer s.capsMu.RUnlock()
	return s.reasoning[strings.TrimSpace(native)]
}

// codebuddyServerRequestHandler is declared in permissions.go.

// resolveExecutable finds the CodeBuddy CLI. An explicitly configured path or
// CODEBUDDY_CLI_BIN that is not executable is an actionable error, never a
// silent fallback to another installation.
func resolveExecutable(cache *acp.ExecutableCache, configured string) (string, error) {
	if cache == nil {
		cache = &acp.ExecutableCache{}
	}
	if c := strings.TrimSpace(configured); c != "" {
		if resolved, ok := cache.CheckExecutable(c); ok {
			return resolved, nil
		}
		return "", fmt.Errorf("codebuddycliacp: configured executable %q is not an executable file", c)
	}
	if env := strings.TrimSpace(os.Getenv("CODEBUDDY_CLI_BIN")); env != "" {
		if resolved, ok := cache.CheckExecutable(env); ok {
			return resolved, nil
		}
		return "", fmt.Errorf("codebuddycliacp: CODEBUDDY_CLI_BIN %q is not an executable file", env)
	}
	names := []string{"codebuddy"}
	if isWindows() {
		// npm installs .cmd shims on Windows; prefer native images first.
		names = []string{"codebuddy.exe", "codebuddy.cmd", "codebuddy.bat", "codebuddy"}
	}
	for _, name := range names {
		if resolved, err := cache.LookPath(name); err == nil {
			return resolved, nil
		}
	}
	return "", fmt.Errorf("codebuddy CLI executable not found; install with: npm install -g @tencent-ai/codebuddy-code, or set CODEBUDDY_CLI_BIN")
}

func (s *codebuddySpec) command(workspace string, args ...string) ([]string, string, []string, error) {
	cmd := []string{s.exe}
	if isWindows() {
		switch strings.ToLower(filepath.Ext(s.exe)) {
		case ".cmd", ".bat":
			// Use the npm package's bin entry directly, never the shell shim.
			entry := filepath.Join(filepath.Dir(s.exe), "node_modules", "@tencent-ai", "codebuddy-code", "bin", "codebuddy")
			if info, err := os.Stat(entry); err != nil || !info.Mode().IsRegular() {
				return nil, "", nil, fmt.Errorf("codebuddycliacp: npm entry point not found beside Windows shim")
			}
			node, err := s.cfg.ExeCache.LookPath("node.exe")
			if err != nil {
				return nil, "", nil, fmt.Errorf("codebuddycliacp: node.exe is required for the Windows npm installation")
			}
			cmd = []string{node, entry}
		case ".exe":
		default:
			return nil, "", nil, fmt.Errorf("codebuddycliacp: expected a Windows executable or npm shim")
		}
	}
	// The plugin host already restricts this process's execution environment.
	env := append(os.Environ(), "CODEBUDDY_CODE_DISABLE_BACKGROUND_TASKS=1")
	return append(cmd, args...), workspace, env, nil
}

func isWindows() bool {
	return runtime.GOOS == "windows"
}

// New returns a runtime backend that invokes the CodeBuddy CLI via ACP stdio.
// Model inventory is enumerated live from the agent (ACP session/new); no
// static model list is kept.
func New(cfg Config) (*Engine, error) {
	cache := cfg.ExeCache
	if cache == nil {
		cache = &acp.ExecutableCache{}
	}
	cfg.ExeCache = cache
	spec := &codebuddySpec{
		cfg:         cfg,
		index:       acp.NewModelIndex(nil),
		prefixSlash: vendorPrefix + "/",
	}
	workspace := acp.WorkspacePolicy{
		DefaultDir:      cfg.DefaultWorkspace,
		RequireExplicit: spec.RequiresExplicitWorkspace(),
	}
	exe, exeErr := resolveExecutable(cache, cfg.Executable)
	spec.exe = exe
	inv := cfg.Inventory
	if inv == nil {
		if exeErr != nil {
			inv = modelinventory.ErrorProvider{Err: exeErr}
		} else {
			inv = newSessionModelsProvider(spec, nil, cfg.DefaultWorkspace)
		}
	}
	return newCodeBuddyBackend(spec, workspace, cfg, nil, exeErr, cache, exe, inv), nil
}

// NewWithStarter is like New but injects a custom ProcessStarter for testing.
// Production code should use New; tests use this to inject a scripted ACP
// agent that simulates the CodeBuddy CLI without spawning a real binary.
func NewWithStarter(cfg Config, starter acp.ProcessStarter) *Engine {
	cache := cfg.ExeCache
	if cache == nil {
		cache = &acp.ExecutableCache{}
	}
	cfg.ExeCache = cache
	exe := strings.TrimSpace(cfg.Executable)
	if exe == "" {
		exe = "codebuddy.exe"
	}
	spec := &codebuddySpec{
		cfg:         cfg,
		index:       acp.NewModelIndex(nil),
		prefixSlash: vendorPrefix + "/",
		exe:         exe,
	}
	workspace := acp.WorkspacePolicy{
		DefaultDir:      cfg.DefaultWorkspace,
		RequireExplicit: spec.RequiresExplicitWorkspace(),
	}
	inv := cfg.Inventory
	if inv == nil {
		inv = newSessionModelsProvider(spec, starter, cfg.DefaultWorkspace)
	}
	return newCodeBuddyBackend(spec, workspace, cfg, starter, nil, cache, exe, inv)
}

// newCodeBuddyBackend assembles the shared subprocess backend from a
// normalized spec, workspace and config. starter, if non-nil, overrides the
// default OS process starter. exeErr is surfaced from the Open closure so
// callers see startup errors early.
func newCodeBuddyBackend(spec *codebuddySpec, workspace acp.WorkspacePolicy, cfg Config, starter acp.ProcessStarter, exeErr error, cache *acp.ExecutableCache, exePath string, inventory modelinventory.Provider) *Engine {
	staleKillDelay := cfg.StaleKillDelay
	if staleKillDelay <= 0 {
		staleKillDelay = cfg.IdleTimeout
		if staleKillDelay <= 0 {
			staleKillDelay = 5 * time.Minute
		}
	}
	backendCfg := acp.SubprocessBackendConfig{
		Protocol:  acp.NewACPProtocol(spec, nil),
		Workspace: workspace,
		Pool: acp.RuntimePoolConfig{
			IdleTimeout:    cfg.IdleTimeout,
			StaleKillDelay: staleKillDelay,
			MaxRuntimes:    4,
			ClaimWait:      5 * time.Second,
		},
	}
	if starter != nil {
		backendCfg.ProcessStarter = starter
	}
	backend := acp.NewSubprocessBackend(backendCfg)
	return &Engine{
		Inventory: inventory,
		spec:      spec,
		exeCache:  cache,
		exePath:   exePath,
		closeFn:   backend.Close,
		open: func(ctx context.Context, call *aipapi.Call) (aipapi.ManagedEventStream, error) {
			if exeErr != nil {
				return nil, exeErr
			}
			call = withDefaultWorkspace(call, cfg.DefaultWorkspace)
			if _, err := spec.resolveNativeModel(acp.CallRouteModel(call, "acp.model")); err != nil {
				return nil, err
			}
			return backend.Open(ctx, call)
		},
	}
}

func withDefaultWorkspace(call *aipapi.Call, workspace string) *aipapi.Call {
	workspace = strings.TrimSpace(workspace)
	if call == nil || workspace == "" {
		return call
	}
	cp := *call
	if cp.Extensions == nil {
		cp.Extensions = map[string]jsoncodec.RawMessage{}
	} else {
		ext := make(map[string]jsoncodec.RawMessage, len(cp.Extensions)+1)
		maps.Copy(ext, cp.Extensions)
		cp.Extensions = ext
	}
	if _, ok := cp.Extensions["acp.cwd"]; ok {
		return &cp
	}
	raw, _ := jsoncodec.Marshal(workspace)
	cp.Extensions["acp.cwd"] = raw
	return &cp
}
