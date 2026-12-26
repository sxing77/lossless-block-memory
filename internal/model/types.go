package model

import "time"

// Config represents .lbm/lbm.yaml
type Config struct {
	Name           string `yaml:"name"`
	InheritGlobal  bool   `yaml:"inherit_global"`
	DeviceID       string `yaml:"device_id,omitempty"`
	BlockMaxBytes  int    `yaml:"block_max_bytes"`  // default 65536 (64KB raw per compressed block)
	BlockMaxItems  int    `yaml:"block_max_items"`  // default 32
	PackMaxBytes   int    `yaml:"pack_max_bytes"`   // default 8MB raw per .zstpack file
	PinTokenBudget int    `yaml:"pin_token_budget"` // default 2000 soft token limit for always-injected pins
	RemoteBaseURL  string `yaml:"remote_base_url,omitempty"`
}

func DefaultConfig(name, deviceID string) Config {
	return Config{
		Name:           name,
		InheritGlobal:  true,
		DeviceID:       deviceID,
		BlockMaxBytes:  64 * 1024,
		BlockMaxItems:  32,
		PackMaxBytes:   8 * 1024 * 1024,
		PinTokenBudget: 2000,
	}
}

// PinFrontmatter represents YAML frontmatter of pins/*.md
type PinFrontmatter struct {
	ID         string   `yaml:"id"`
	Priority   int      `yaml:"priority"`
	Scope      string   `yaml:"scope"`  // global | project
	Inject     string   `yaml:"inject"` // always | lookup
	Status     string   `yaml:"status"` // active | superseded
	Supersedes []string `yaml:"supersedes,omitempty"`
	UpdatedAt  string   `yaml:"updated_at"`
	Author     string   `yaml:"author,omitempty"`
	Tags       []string `yaml:"tags,omitempty"`
}

// Pin represents a parsed pin file
type Pin struct {
	Meta     PinFrontmatter
	FilePath string
	RelPath  string
	Body     string
	Vault    string // "global" or "project"
}

// Record represents a lossless record stored in hot/*.jsonl or sealed packs/<ns>/*.zstpack
type Record struct {
	RefID         string   `json:"ref_id"`
	Namespace     string   `json:"namespace,omitempty"` // chat | stash | notes | kb (default inferred from source_type)
	TS            int64    `json:"ts"`
	SourceType    string   `json:"source_type"`              // chat | doc | book | table | asset | note | stash
	SourcePath    string   `json:"source_path,omitempty"`    // original file path or relative path
	Locator       string   `json:"locator,omitempty"`        // Sheet:9月!R12 | Page 4 | Lines 1-50
	ExtractMethod string   `json:"extract_method,omitempty"` // native | ocr | manual
	ExtractConf   float64  `json:"extract_conf,omitempty"`   // 0.0 - 1.0
	Status        string   `json:"status,omitempty"`         // ok | unreadable
	FailReason    string   `json:"fail_reason,omitempty"`    // populated when status == unreadable
	SessionID     string   `json:"session_id,omitempty"`     // chat group / book id / folder
	Seq           int      `json:"seq,omitempty"`            // sequential order within session_id
	Speakers      []string `json:"speakers,omitempty"`       // participants / entities
	Tags          []string `json:"tags,omitempty"`           // tags
	Summary       string   `json:"summary,omitempty"`        // compact 1-line summary
	Content       string   `json:"content"`                  // 100% lossless content
	AssetRefs     []string `json:"asset_refs,omitempty"`     // linked asset sha256 or ref_ids
	ContentSHA256 string   `json:"content_sha256,omitempty"` // integrity checksum
}

// LedgerEvent represents an append-only event in ledger/*.jsonl
type LedgerEvent struct {
	Project    string         `json:"project,omitempty"`
	Source     string         `json:"source,omitempty"`
	Category   string         `json:"category,omitempty"`
	Topic      string         `json:"topic,omitempty"`
	Confirmed  bool           `json:"confirmed,omitempty"`
	Revoke     string         `json:"revoke,omitempty"`
	Conflicts  string         `json:"conflicts,omitempty"`
	ExpiresAt  int64          `json:"expires_at,omitempty"`
	ID         string         `json:"id"`
	TS         int64          `json:"ts"`
	Kind       string         `json:"kind"`                 // task | decision | milestone
	TaskID     string         `json:"task_id,omitempty"`    // for kind == task
	Title      string         `json:"title,omitempty"`      // short task title
	Status     string         `json:"status,omitempty"`     // pending | doing | done | review | blocked
	DependsOn  []string       `json:"depends_on,omitempty"` // optional task dependency IDs
	Agent      string         `json:"agent,omitempty"`      // codex | opencode | antigravity | human
	RefIDs     []string       `json:"ref_ids,omitempty"`    // linked lossless record ref_ids
	Summary    string         `json:"summary,omitempty"`
	Payload    map[string]any `json:"payload,omitempty"`
	Note       string         `json:"note,omitempty"`
	Supersedes string         `json:"supersedes,omitempty"`
}

// AssetSidecar represents assets/sidecars/<sha256>.json
type AssetSidecar struct {
	RefID         string   `json:"ref_id"`
	SHA256        string   `json:"sha256"`
	Mode          string   `json:"mode"` // copy | link
	BlobPath      string   `json:"blob_path,omitempty"`
	SourcePath    string   `json:"source_path"`
	FileName      string   `json:"file_name"`
	MediaType     string   `json:"media_type"`
	SizeBytes     int64    `json:"size_bytes"`
	MTime         int64    `json:"mtime"`
	ExtractMethod string   `json:"extract_method,omitempty"` // native | ocr | caption
	ExtractConf   float64  `json:"extract_conf,omitempty"`
	Status        string   `json:"status"` // ok | unreadable
	FailReason    string   `json:"fail_reason,omitempty"`
	Description   string   `json:"description,omitempty"`
	Prompt        string   `json:"prompt,omitempty"`
	OCRText       string   `json:"ocr_text,omitempty"`
	Tags          []string `json:"tags,omitempty"`
	CreatedAt     int64    `json:"created_at"`
}

// PackEntry describes one sealed .zstpack in packs/manifest.json
type PackEntry struct {
	PackID     string `json:"pack_id"`
	Namespace  string `json:"namespace,omitempty"` // chat | stash | notes | kb | default
	PackFile   string `json:"pack_file"`           // relative under packs/, e.g. kb/p-20261130-a1b2.zstpack
	BlocksFile string `json:"blocks_file"`         // relative under packs/, e.g. kb/p-20261130-a1b2.blocks.bin
	BlockCount int    `json:"block_count"`
	ItemCount  int    `json:"item_count"`
	RawBytes   int64  `json:"raw_bytes"`
	PackBytes  int64  `json:"pack_bytes"`
	MinTS      int64  `json:"min_ts"`
	MaxTS      int64  `json:"max_ts"`
	SHA256     string `json:"sha256"`
	CreatedAt  string `json:"created_at"`
}

// PackManifest represents packs/manifest.json
type PackManifest struct {
	Version   int         `json:"version"`
	UpdatedAt string      `json:"updated_at"`
	Packs     []PackEntry `json:"packs"`
}

func NowUnix() int64 {
	return time.Now().Unix()
}

func NowRFC3339() string {
	return time.Now().Format(time.RFC3339)
}
