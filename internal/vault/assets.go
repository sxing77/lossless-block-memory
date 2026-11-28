package vault

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lossless-block-memory/lbm/internal/model"
)

type AssetOptions struct {
	LinkOnly      bool
	Description   string
	Prompt        string
	OCRText       string
	ExtractMethod string
	ExtractConf   float64
	Status        string // ok | unreadable
	FailReason    string
	Tags          []string
	SourcePath    string // optional display path override
}

// RegisterAsset registers a binary/image/document asset in copy or link-only mode and writes its sidecar.
func RegisterAsset(v *Vault, filePath string, opts AssetOptions) (model.AssetSidecar, error) {
	absPath, err := filepath.Abs(filePath)
	if err != nil {
		return model.AssetSidecar{}, err
	}
	info, err := os.Stat(absPath)
	if err != nil {
		return model.AssetSidecar{}, err
	}
	if info.IsDir() {
		return model.AssetSidecar{}, fmt.Errorf("%s is a directory", filePath)
	}

	sumHex, err := hashFileSHA256(absPath)
	if err != nil {
		return model.AssetSidecar{}, err
	}

	ext := strings.ToLower(filepath.Ext(absPath))
	mediaType := mime.TypeByExtension(ext)
	if mediaType == "" {
		mediaType = "application/octet-stream"
	}

	mode := "copy"
	blobRel := ""
	if opts.LinkOnly {
		mode = "link"
	} else {
		blobsDir := filepath.Join(v.RootDir, "assets", "blobs")
		if err := os.MkdirAll(blobsDir, 0o755); err != nil {
			return model.AssetSidecar{}, err
		}
		blobName := sumHex + ext
		blobDest := filepath.Join(blobsDir, blobName)
		blobRel = filepath.ToSlash(filepath.Join("assets", "blobs", blobName))
		if _, err := os.Stat(blobDest); os.IsNotExist(err) {
			if err := copyFile(absPath, blobDest); err != nil {
				return model.AssetSidecar{}, err
			}
		}
	}

	srcPath := opts.SourcePath
	if srcPath == "" {
		if opts.LinkOnly {
			srcPath = absPath
		} else if rel, err := filepath.Rel(v.WorkDir, absPath); err == nil && !strings.HasPrefix(rel, "..") {
			srcPath = filepath.ToSlash(rel)
		} else {
			srcPath = absPath
		}
	}

	status := opts.Status
	if status == "" {
		status = "ok"
	}
	method := opts.ExtractMethod
	if method == "" {
		if opts.OCRText != "" {
			method = "ocr"
		} else {
			method = "caption"
		}
	}

	sidecar := model.AssetSidecar{
		RefID:         "a_" + sumHex[:12],
		SHA256:        sumHex,
		Mode:          mode,
		BlobPath:      blobRel,
		SourcePath:    srcPath,
		FileName:      filepath.Base(absPath),
		MediaType:     mediaType,
		SizeBytes:     info.Size(),
		MTime:         info.ModTime().Unix(),
		ExtractMethod: method,
		ExtractConf:   opts.ExtractConf,
		Status:        status,
		FailReason:    opts.FailReason,
		Description:   opts.Description,
		Prompt:        opts.Prompt,
		OCRText:       opts.OCRText,
		Tags:          opts.Tags,
		CreatedAt:     model.NowUnix(),
	}

	sidecarsDir := filepath.Join(v.RootDir, "assets", "sidecars")
	if err := os.MkdirAll(sidecarsDir, 0o755); err != nil {
		return model.AssetSidecar{}, err
	}
	sidecarPath := filepath.Join(sidecarsDir, sumHex+".json")
	data, err := json.MarshalIndent(sidecar, "", "  ")
	if err != nil {
		return model.AssetSidecar{}, err
	}
	if err := os.WriteFile(sidecarPath, data, 0o644); err != nil {
		return model.AssetSidecar{}, err
	}
	return sidecar, nil
}

// LoadAllAssets loads all asset sidecar JSON files from assets/sidecars/.
func LoadAllAssets(v *Vault) ([]model.AssetSidecar, error) {
	dir := filepath.Join(v.RootDir, "assets", "sidecars")
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var files []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
			files = append(files, e.Name())
		}
	}
	sort.Strings(files)

	var out []model.AssetSidecar
	for _, name := range files {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return nil, err
		}
		var sc model.AssetSidecar
		if err := json.Unmarshal(data, &sc); err != nil {
			return nil, fmt.Errorf("parse sidecar %s: %w", name, err)
		}
		out = append(out, sc)
	}
	return out, nil
}

// HashFileSHA256 computes SHA-256 hex digest of a file on disk.
func HashFileSHA256(path string) (string, error) {
	return hashFileSHA256(path)
}

func hashFileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()
	if _, err := io.Copy(out, in); err != nil {
		return err
	}
	return out.Close()
}
