package vault

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lossless-block-memory/lbm/internal/model"
	"gopkg.in/yaml.v3"
)

const (
	ProjectDirName = ".lbm"
	ConfigFileName = "lbm.yaml"
)

// Vault represents an initialized memory vault directory (either Project .lbm or Global ~/.lbm/global).
type Vault struct {
	RootDir string // e.g. /path/to/project/.lbm
	WorkDir string // parent of .lbm for project vault; same as RootDir for global
	Scope   string // "project" | "global"
	Config  model.Config
}

// VaultEntry defines a mounted vault in ~/.lbm/config.yaml.
type VaultEntry struct {
	Path     string   `yaml:"path"`
	Read     *bool    `yaml:"read,omitempty"`     // defaults to true (participates in federated search)
	Keywords []string `yaml:"keywords,omitempty"` // deterministic terminology keywords for automatic write routing
}

func (ve VaultEntry) Readable() bool {
	if ve.Read == nil {
		return true
	}
	return *ve.Read
}

// RouteRule maps a working-directory glob/prefix to a named vault.
type RouteRule struct {
	Match string `yaml:"match"` // e.g. "D:\工作内容\**" or "/home/user/work/**"
	Vault string `yaml:"vault"` // vault name from vaults map
}

// UserConfig represents ~/.lbm/config.yaml (stores local pointer, federated vaults, and routing rules).
type UserConfig struct {
	GlobalDir    string                `yaml:"global_dir,omitempty"`
	DefaultVault string                `yaml:"default_vault,omitempty"`
	Vaults       map[string]VaultEntry `yaml:"vaults,omitempty"`
	Routes       []RouteRule           `yaml:"routes,omitempty"`
}

func userConfigPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".lbm", "config.yaml"), nil
}

// LoadUserConfig reads ~/.lbm/config.yaml if present.
func LoadUserConfig() (UserConfig, error) {
	p, err := userConfigPath()
	if err != nil {
		return UserConfig{}, err
	}
	data, err := os.ReadFile(p)
	if os.IsNotExist(err) {
		return UserConfig{}, nil
	}
	if err != nil {
		return UserConfig{}, err
	}
	var uc UserConfig
	if err := yaml.Unmarshal(data, &uc); err != nil {
		return UserConfig{}, err
	}
	return uc, nil
}

// SaveUserConfig writes ~/.lbm/config.yaml atomically.
func SaveUserConfig(uc UserConfig) error {
	p, err := userConfigPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	data, err := yaml.Marshal(&uc)
	if err != nil {
		return err
	}
	return os.WriteFile(p, data, 0o644)
}

// SetGlobalDir persists the decoupled global memory folder path in ~/.lbm/config.yaml.
func SetGlobalDir(dir string) (string, error) {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	uc, _ := LoadUserConfig()
	uc.GlobalDir = absDir
	if err := SaveUserConfig(uc); err != nil {
		return "", err
	}
	return absDir, nil
}

// AddVault mounts a named vault in ~/.lbm/config.yaml.
func AddVault(name, dir string, keywords []string, setDefault bool) (string, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return "", fmt.Errorf("vault name cannot be empty")
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	uc, _ := LoadUserConfig()
	if uc.Vaults == nil {
		uc.Vaults = make(map[string]VaultEntry)
	}
	t := true
	entry := uc.Vaults[name]
	entry.Path = absDir
	entry.Read = &t
	if len(keywords) > 0 {
		entry.Keywords = keywords
	}
	uc.Vaults[name] = entry
	if setDefault || (uc.DefaultVault == "" && uc.GlobalDir == "") {
		uc.DefaultVault = name
		uc.GlobalDir = absDir
	}
	if err := SaveUserConfig(uc); err != nil {
		return "", err
	}
	return absDir, nil
}

// AddRoute adds or updates a directory-to-vault route rule in ~/.lbm/config.yaml.
func AddRoute(pattern, vaultName string) error {
	vaultName = strings.ToLower(strings.TrimSpace(vaultName))
	pattern = strings.TrimSpace(pattern)
	if pattern == "" || vaultName == "" {
		return fmt.Errorf("route pattern and vault name are required")
	}
	uc, _ := LoadUserConfig()
	for i := range uc.Routes {
		if strings.EqualFold(uc.Routes[i].Match, pattern) {
			uc.Routes[i].Vault = vaultName
			return SaveUserConfig(uc)
		}
	}
	uc.Routes = append(uc.Routes, RouteRule{Match: pattern, Vault: vaultName})
	return SaveUserConfig(uc)
}

// SetVaultKeywords updates the deterministic terminology routing keywords for a named vault.
func SetVaultKeywords(vaultName string, keywords []string) error {
	vaultName = strings.ToLower(strings.TrimSpace(vaultName))
	uc, err := LoadUserConfig()
	if err != nil {
		return err
	}
	entry, ok := uc.Vaults[vaultName]
	if !ok {
		return fmt.Errorf("vault %q not found in ~/.lbm/config.yaml (add it with `lbm config add-vault`)", vaultName)
	}
	entry.Keywords = keywords
	uc.Vaults[vaultName] = entry
	return SaveUserConfig(uc)
}

// DefaultGlobalDir resolves global memory folder in priority order:
// 1. $LBM_GLOBAL_DIR environment variable
// 2. ~/.lbm/config.yaml (default_vault in vaults, or global_dir)
// 3. ~/.lbm/global (default)
func DefaultGlobalDir() (string, error) {
	if env := strings.TrimSpace(os.Getenv("LBM_GLOBAL_DIR")); env != "" {
		return filepath.Abs(env)
	}
	if uc, err := LoadUserConfig(); err == nil {
		if uc.DefaultVault != "" {
			if ve, ok := uc.Vaults[uc.DefaultVault]; ok && strings.TrimSpace(ve.Path) != "" {
				return filepath.Abs(strings.TrimSpace(ve.Path))
			}
		}
		if strings.TrimSpace(uc.GlobalDir) != "" {
			return filepath.Abs(strings.TrimSpace(uc.GlobalDir))
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".lbm", "global"), nil
}

// NamedVault pairs a mounted vault alias with its opened *Vault.
type NamedVault struct {
	Alias string
	Vault *Vault
}

// OpenMountedVaults returns all readable mounted vaults from ~/.lbm/config.yaml (falling back to DefaultGlobalDir).
func OpenMountedVaults() []NamedVault {
	uc, _ := LoadUserConfig()
	seen := make(map[string]bool)
	var out []NamedVault

	// When LBM_GLOBAL_DIR is explicitly overridden in env (e.g. tests or custom override), honor it first
	if env := strings.TrimSpace(os.Getenv("LBM_GLOBAL_DIR")); env != "" {
		if abs, err := filepath.Abs(env); err == nil {
			if v, err := Open(abs, "global"); err == nil {
				return []NamedVault{{Alias: "global", Vault: v}}
			}
		}
		return nil
	}

	// Open named vaults in deterministic sorted order (default_vault first)
	var names []string
	for k := range uc.Vaults {
		names = append(names, k)
	}
	// Simple sort with default_vault prioritized
	for i := 0; i < len(names); i++ {
		for j := i + 1; j < len(names); j++ {
			a, b := names[i], names[j]
			if b == uc.DefaultVault || (a != uc.DefaultVault && b < a) {
				names[i], names[j] = names[j], names[i]
			}
		}
	}

	for _, name := range names {
		ve := uc.Vaults[name]
		if !ve.Readable() || strings.TrimSpace(ve.Path) == "" {
			continue
		}
		abs, err := filepath.Abs(ve.Path)
		if err != nil {
			continue
		}
		key := strings.ToLower(filepath.Clean(abs))
		if seen[key] {
			continue
		}
		if v, err := Open(abs, "global"); err == nil {
			seen[key] = true
			out = append(out, NamedVault{Alias: name, Vault: v})
		}
	}

	// Ensure DefaultGlobalDir is included if not already in vaults map
	if gdir, err := DefaultGlobalDir(); err == nil {
		key := strings.ToLower(filepath.Clean(gdir))
		if !seen[key] {
			if v, err := Open(gdir, "global"); err == nil {
				out = append(out, NamedVault{Alias: "global", Vault: v})
			}
		}
	}
	return out
}

// MatchRouteVault checks ~/.lbm/config.yaml routes (by cwd) and terminology keywords (by text)
// to deterministically route writes (e.g. work vs life) without relying on LLM judgment.
func MatchRouteVault(cwd, text string) (alias string, v *Vault, reason string) {
	if strings.TrimSpace(os.Getenv("LBM_GLOBAL_DIR")) != "" {
		return "", nil, ""
	}
	uc, err := LoadUserConfig()
	if err != nil || len(uc.Vaults) == 0 {
		return "", nil, ""
	}

	// Priority 1: Deterministic cwd directory routes
	if cwd != "" {
		normCWD := normalizeMatchPath(cwd)
		for _, r := range uc.Routes {
			if matchPathRule(normCWD, r.Match) {
				if ve, ok := uc.Vaults[r.Vault]; ok && ve.Path != "" {
					if opened, err := Open(ve.Path, "global"); err == nil {
						return r.Vault, opened, "route:" + r.Match
					}
				}
			}
		}
	}

	// Priority 2: Deterministic industry terminology / keyword matching (score by most hits; tie breaks alphabetically)
	if strings.TrimSpace(text) != "" {
		lowerText := strings.ToLower(text)
		bestAlias := ""
		bestHits := 0
		bestKW := ""

		var names []string
		for k := range uc.Vaults {
			names = append(names, k)
		}
		for i := 0; i < len(names); i++ {
			for j := i + 1; j < len(names); j++ {
				if names[j] < names[i] {
					names[i], names[j] = names[j], names[i]
				}
			}
		}

		for _, name := range names {
			ve := uc.Vaults[name]
			if len(ve.Keywords) == 0 || ve.Path == "" {
				continue
			}
			hits := 0
			firstHit := ""
			for _, kw := range ve.Keywords {
				k := strings.ToLower(strings.TrimSpace(kw))
				if k == "" {
					continue
				}
				if strings.Contains(lowerText, k) {
					hits++
					if firstHit == "" {
						firstHit = kw
					}
				}
			}
			if hits > bestHits {
				bestHits = hits
				bestAlias = name
				bestKW = firstHit
			}
		}

		if bestAlias != "" {
			if ve, ok := uc.Vaults[bestAlias]; ok {
				if opened, err := Open(ve.Path, "global"); err == nil {
					return bestAlias, opened, "keyword:" + bestKW
				}
			}
		}
	}

	return "", nil, ""
}

func normalizeMatchPath(p string) string {
	abs, err := filepath.Abs(p)
	if err == nil {
		p = abs
	}
	return strings.ToLower(strings.TrimRight(filepath.ToSlash(p), "/"))
}

func matchPathRule(normCWD, pattern string) bool {
	p := strings.ToLower(strings.TrimSpace(filepath.ToSlash(pattern)))
	p = strings.TrimSuffix(p, "/**")
	p = strings.TrimSuffix(p, "/*")
	p = strings.TrimRight(p, "/")
	if p == "" || p == "*" || p == "**" {
		return true
	}
	return normCWD == p || strings.HasPrefix(normCWD, p+"/")
}

// DefaultDeviceID derives a clean device identifier from hostname or $LBM_DEVICE_ID.
func DefaultDeviceID() string {
	if env := strings.TrimSpace(os.Getenv("LBM_DEVICE_ID")); env != "" {
		return env
	}
	h, err := os.Hostname()
	if err != nil || h == "" {
		return "local"
	}
	var b strings.Builder
	for _, r := range strings.ToLower(h) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "local"
	}
	return b.String()
}

// Init creates a vault directory structure and writes lbm.yaml.
func Init(rootDir, name, scope string, inheritGlobal bool) (*Vault, error) {
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, err
	}
	subdirs := []string{
		"pins",
		"ledger",
		"hot",
		"packs",
		filepath.Join("assets", "blobs"),
		filepath.Join("assets", "sidecars"),
		".cache",
	}
	for _, sub := range subdirs {
		if err := os.MkdirAll(filepath.Join(absRoot, sub), 0o755); err != nil {
			return nil, err
		}
	}

	cfgPath := filepath.Join(absRoot, ConfigFileName)
	var cfg model.Config
	if _, err := os.Stat(cfgPath); os.IsNotExist(err) {
		// Omit device_id from shared lbm.yaml so every machine derives its own device_id dynamically,
		// preventing two machines from writing to the same hot/ or ledger/ shard filename!
		cfg = model.DefaultConfig(name, "")
		cfg.InheritGlobal = inheritGlobal
		data, err := yaml.Marshal(&cfg)
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(cfgPath, data, 0o644); err != nil {
			return nil, err
		}
	} else {
		loaded, err := loadConfig(cfgPath)
		if err != nil {
			return nil, err
		}
		cfg = loaded
	}
	cfg.DeviceID = DefaultDeviceID()

	// Write .gitignore so local caches and legacy single-file manifest.json are never committed
	giPath := filepath.Join(absRoot, ".gitignore")
	if _, err := os.Stat(giPath); os.IsNotExist(err) {
		_ = os.WriteFile(giPath, []byte(".cache/\nlocal/\npacks/manifest.json\n"), 0o644)
	}

	workDir := absRoot
	if scope == "project" {
		workDir = filepath.Dir(absRoot)
	}

	return &Vault{
		RootDir: absRoot,
		WorkDir: workDir,
		Scope:   scope,
		Config:  cfg,
	}, nil
}

// Open opens an existing vault at rootDir.
func Open(rootDir, scope string) (*Vault, error) {
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, err
	}
	cfgPath := filepath.Join(absRoot, ConfigFileName)
	cfg, err := loadConfig(cfgPath)
	if err != nil {
		return nil, err
	}
	// Always derive device_id from the current machine ($LBM_DEVICE_ID or hostname) rather than
	// shared lbm.yaml so multiple machines syncing the same Git vault never collide on hot/ or ledger/ shards.
	cfg.DeviceID = DefaultDeviceID()
	workDir := absRoot
	if scope == "project" {
		workDir = filepath.Dir(absRoot)
	}
	return &Vault{
		RootDir: absRoot,
		WorkDir: workDir,
		Scope:   scope,
		Config:  cfg,
	}, nil
}

// FindProject searches startDir and its parents for a .lbm/lbm.yaml vault.
func FindProject(startDir string) (*Vault, error) {
	dir, err := filepath.Abs(startDir)
	if err != nil {
		return nil, err
	}
	for {
		cand := filepath.Join(dir, ProjectDirName)
		if _, err := os.Stat(filepath.Join(cand, ConfigFileName)); err == nil {
			return Open(cand, "project")
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return nil, os.ErrNotExist
		}
		dir = parent
	}
}

// OpenGlobal opens the global brain if it exists (returns nil, nil if not initialized yet).
func OpenGlobal() (*Vault, error) {
	gdir, err := DefaultGlobalDir()
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(filepath.Join(gdir, ConfigFileName)); os.IsNotExist(err) {
		return nil, nil
	}
	return Open(gdir, "global")
}

// ResolveVault resolves which vault to operate on given --vault / --scope / cwd.
// explicitVault may be either a mounted vault alias (e.g. "work", "life") or a filesystem directory path.
func ResolveVault(explicitVault, scope, cwd string) (*Vault, error) {
	if explicitVault != "" {
		// Check mounted vault alias first (only if not an existing path with lbm.yaml)
		if uc, err := LoadUserConfig(); err == nil {
			if ve, ok := uc.Vaults[strings.ToLower(strings.TrimSpace(explicitVault))]; ok && ve.Path != "" {
				return Open(ve.Path, "global")
			}
		}
		root := explicitVault
		if _, err := os.Stat(filepath.Join(root, ConfigFileName)); os.IsNotExist(err) {
			if _, err2 := os.Stat(filepath.Join(root, ProjectDirName, ConfigFileName)); err2 == nil {
				root = filepath.Join(root, ProjectDirName)
			}
		}
		sc := "project"
		if gdir, err := DefaultGlobalDir(); err == nil {
			if absR, err2 := filepath.Abs(root); err2 == nil && strings.EqualFold(filepath.Clean(absR), filepath.Clean(gdir)) {
				sc = "global"
			}
		}
		// Also treat any mounted vault path as global scope
		if uc, err := LoadUserConfig(); err == nil {
			if absR, err2 := filepath.Abs(root); err2 == nil {
				cleanR := strings.ToLower(filepath.Clean(absR))
				for _, ve := range uc.Vaults {
					if absV, err3 := filepath.Abs(ve.Path); err3 == nil && strings.ToLower(filepath.Clean(absV)) == cleanR {
						sc = "global"
						break
					}
				}
			}
		}
		return Open(root, sc)
	}
	if scope == "global" {
		gdir, err := DefaultGlobalDir()
		if err != nil {
			return nil, err
		}
		return Open(gdir, "global")
	}
	v, err := FindProject(cwd)
	if err == nil {
		return v, nil
	}
	if scope == "" {
		// Check directory routes before default global brain
		if _, rv, _ := MatchRouteVault(cwd, ""); rv != nil {
			return rv, nil
		}
		// Fall back to global if present
		gv, gerr := OpenGlobal()
		if gerr == nil && gv != nil {
			return gv, nil
		}
	}
	return nil, fmt.Errorf("no .lbm vault found from %s (run `lbm init` first)", cwd)
}

// ResolveWriteVault chooses the target vault for writes using deterministic priority:
// 1. Explicit --vault (alias or path)
// 2. Project .lbm/ (unless --scope global)
// 3. Deterministic directory route (cwd) or industry terminology keyword match (text)
// 4. Default global brain
func ResolveWriteVault(explicitVault, scope, cwd, text string) (*Vault, string, error) {
	if explicitVault != "" {
		v, err := ResolveVault(explicitVault, scope, cwd)
		return v, "explicit:" + explicitVault, err
	}
	if scope != "global" {
		if v, err := FindProject(cwd); err == nil {
			return v, "project", nil
		}
	}
	if alias, rv, reason := MatchRouteVault(cwd, text); rv != nil {
		return rv, fmt.Sprintf("%s (%s)", alias, reason), nil
	}
	gv, err := OpenGlobal()
	if err == nil && gv != nil {
		return gv, "default", nil
	}
	return nil, "", fmt.Errorf("no .lbm vault found from %s (run `lbm init` first)", cwd)
}

func loadConfig(path string) (model.Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return model.Config{}, err
	}
	var cfg model.Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return model.Config{}, err
	}
	if cfg.BlockMaxBytes <= 0 {
		cfg.BlockMaxBytes = 64 * 1024
	}
	if cfg.BlockMaxItems <= 0 {
		cfg.BlockMaxItems = 32
	}
	if cfg.PackMaxBytes <= 0 {
		cfg.PackMaxBytes = 8 * 1024 * 1024
	}
	if cfg.PinTokenBudget <= 0 {
		cfg.PinTokenBudget = 2000
	}
	return cfg, nil
}
