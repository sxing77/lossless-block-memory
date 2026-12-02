package vault

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

const AliasesFileName = "aliases.yaml"

// AliasConfig stores synonym groups in <vault>/aliases.yaml or ~/.lbm/aliases.yaml.
// Example:
//
//	groups:
//	  - [hy4, 混元, 混元4]
//	  - [老破小, 房产, 买房]
type AliasConfig struct {
	Groups [][]string `yaml:"groups"`
}

func LoadAliasesFile(path string) (AliasConfig, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return AliasConfig{}, nil
	}
	if err != nil {
		return AliasConfig{}, err
	}
	var cfg AliasConfig
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return AliasConfig{}, err
	}
	return cfg, nil
}

func SaveAliasesFile(path string, cfg AliasConfig) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := yaml.Marshal(&cfg)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

func userAliasesPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".lbm", AliasesFileName)
}

// LoadAliasMap merges ~/.lbm/aliases.yaml and <vault>/aliases.yaml into a lowercase term -> synonym group map.
func LoadAliasMap(v *Vault) map[string][]string {
	var groups [][]string
	if up := userAliasesPath(); up != "" {
		if uc, err := LoadAliasesFile(up); err == nil {
			groups = append(groups, uc.Groups...)
		}
	}
	if v != nil {
		if vc, err := LoadAliasesFile(filepath.Join(v.RootDir, AliasesFileName)); err == nil {
			groups = append(groups, vc.Groups...)
		}
	}
	if len(groups) == 0 {
		return nil
	}
	out := make(map[string][]string)
	for _, g := range groups {
		var cleaned []string
		seen := make(map[string]bool)
		for _, term := range g {
			t := strings.TrimSpace(term)
			tl := strings.ToLower(t)
			if t == "" || seen[tl] {
				continue
			}
			seen[tl] = true
			cleaned = append(cleaned, t)
		}
		if len(cleaned) < 2 {
			continue
		}
		for _, t := range cleaned {
			key := strings.ToLower(t)
			// Merge if term appears in multiple groups
			existing := out[key]
			mSeen := make(map[string]bool)
			var merged []string
			for _, x := range append(existing, cleaned...) {
				xl := strings.ToLower(x)
				if !mSeen[xl] {
					mSeen[xl] = true
					merged = append(merged, x)
				}
			}
			out[key] = merged
		}
	}
	return out
}

// AddAliasGroup adds or merges a synonym group into <vault>/aliases.yaml (or ~/.lbm/aliases.yaml when v==nil).
func AddAliasGroup(v *Vault, terms []string) (string, []string, error) {
	var cleaned []string
	seen := make(map[string]bool)
	for _, t := range terms {
		tr := strings.TrimSpace(t)
		tl := strings.ToLower(tr)
		if tr == "" || seen[tl] {
			continue
		}
		seen[tl] = true
		cleaned = append(cleaned, tr)
	}
	if len(cleaned) < 2 {
		return "", nil, fmt.Errorf("alias group requires at least 2 distinct terms")
	}

	path := userAliasesPath()
	if v != nil {
		path = filepath.Join(v.RootDir, AliasesFileName)
	}
	cfg, err := LoadAliasesFile(path)
	if err != nil {
		return "", nil, err
	}

	// Merge into existing group if any term overlaps
	mergedIdx := -1
	for i, g := range cfg.Groups {
		for _, existing := range g {
			if seen[strings.ToLower(strings.TrimSpace(existing))] {
				mergedIdx = i
				break
			}
		}
		if mergedIdx >= 0 {
			break
		}
	}

	if mergedIdx >= 0 {
		mSeen := make(map[string]bool)
		var merged []string
		for _, x := range append(cfg.Groups[mergedIdx], cleaned...) {
			tr := strings.TrimSpace(x)
			tl := strings.ToLower(tr)
			if tr != "" && !mSeen[tl] {
				mSeen[tl] = true
				merged = append(merged, tr)
			}
		}
		cfg.Groups[mergedIdx] = merged
		cleaned = merged
	} else {
		cfg.Groups = append(cfg.Groups, cleaned)
	}

	if err := SaveAliasesFile(path, cfg); err != nil {
		return "", nil, err
	}
	return path, cleaned, nil
}

// RemoveAliasTerm removes a term (or entire group if < 2 terms remain) from aliases.yaml.
func RemoveAliasTerm(v *Vault, term string) (string, bool, error) {
	path := userAliasesPath()
	if v != nil {
		path = filepath.Join(v.RootDir, AliasesFileName)
	}
	cfg, err := LoadAliasesFile(path)
	if err != nil {
		return path, false, err
	}
	target := strings.ToLower(strings.TrimSpace(term))
	removed := false
	var next [][]string
	for _, g := range cfg.Groups {
		var kept []string
		for _, x := range g {
			if strings.ToLower(strings.TrimSpace(x)) == target {
				removed = true
				continue
			}
			kept = append(kept, x)
		}
		if len(kept) >= 2 {
			next = append(next, kept)
		}
	}
	if !removed {
		return path, false, nil
	}
	cfg.Groups = next
	if err := SaveAliasesFile(path, cfg); err != nil {
		return path, false, err
	}
	return path, true, nil
}
