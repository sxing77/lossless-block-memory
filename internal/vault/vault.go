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

// UserConfig represents ~/.lbm/config.yaml (stores local pointer to decoupled global memory folder).
type UserConfig struct {
	GlobalDir string `yaml:"global_dir,omitempty"`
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

// SetGlobalDir persists the decoupled global memory folder path in ~/.lbm/config.yaml.
func SetGlobalDir(dir string) (string, error) {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	p, err := userConfigPath()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return "", err
	}
	uc, _ := LoadUserConfig()
	uc.GlobalDir = absDir
	data, err := yaml.Marshal(&uc)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		return "", err
	}
	return absDir, nil
}

// DefaultGlobalDir resolves global memory folder in priority order:
// 1. $LBM_GLOBAL_DIR environment variable
// 2. ~/.lbm/config.yaml (global_dir)
// 3. ~/.lbm/global (default)
func DefaultGlobalDir() (string, error) {
	if env := strings.TrimSpace(os.Getenv("LBM_GLOBAL_DIR")); env != "" {
		return filepath.Abs(env)
	}
	if uc, err := LoadUserConfig(); err == nil && strings.TrimSpace(uc.GlobalDir) != "" {
		return filepath.Abs(strings.TrimSpace(uc.GlobalDir))
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".lbm", "global"), nil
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
		cfg = model.DefaultConfig(name, DefaultDeviceID())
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

	// Write .lbm/.gitignore so .cache/ is never committed even if parent repo lacks ignore rule
	giPath := filepath.Join(absRoot, ".gitignore")
	if _, err := os.Stat(giPath); os.IsNotExist(err) {
		_ = os.WriteFile(giPath, []byte(".cache/\nlocal/\n"), 0o644)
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
	if cfg.DeviceID == "" {
		cfg.DeviceID = DefaultDeviceID()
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
func ResolveVault(explicitVault, scope, cwd string) (*Vault, error) {
	if explicitVault != "" {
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
		// Fall back to global if present
		gv, gerr := OpenGlobal()
		if gerr == nil && gv != nil {
			return gv, nil
		}
	}
	return nil, fmt.Errorf("no .lbm vault found from %s (run `lbm init` first)", cwd)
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
