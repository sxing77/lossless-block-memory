package pack

import (
	"bufio"
	"bytes"
	"container/list"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/klauspost/compress/zstd"
	"github.com/lossless-block-memory/lbm/internal/model"
)

// BlockStore abstracts byte-range reads (local pread by default; extensible to HTTP Range).
type BlockStore interface {
	ReadRange(relPath string, start, end int64) ([]byte, error)
	ReadAll(relPath string) ([]byte, error)
}

// LocalFileStore implements BlockStore via local filesystem ReadAt (pread).
type LocalFileStore struct {
	VaultDir string
}

func (s *LocalFileStore) ReadRange(relPath string, start, end int64) ([]byte, error) {
	if end < start {
		return nil, fmt.Errorf("invalid range [%d, %d)", start, end)
	}
	fullPath := filepath.Join(s.VaultDir, filepath.FromSlash(relPath))
	f, err := os.Open(fullPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	size := end - start
	buf := make([]byte, size)
	n, err := f.ReadAt(buf, start)
	if err != nil && err != io.EOF {
		return nil, err
	}
	return buf[:n], nil
}

func (s *LocalFileStore) ReadAll(relPath string) ([]byte, error) {
	fullPath := filepath.Join(s.VaultDir, filepath.FromSlash(relPath))
	return os.ReadFile(fullPath)
}

type blockCacheKey struct {
	packFile string
	blockIdx int
}

type cacheEntry struct {
	key  blockCacheKey
	recs []model.Record
}

// Reader provides fast random-access lossless block decompression with an LRU cache.
type Reader struct {
	store    BlockStore
	dec      *zstd.Decoder
	mu       sync.Mutex
	offsets  map[string][]uint64
	lruList  *list.List
	lruMap   map[blockCacheKey]*list.Element
	capacity int
}

func NewLocalReader(vaultDir string, capacity int) (*Reader, error) {
	return NewReader(&LocalFileStore{VaultDir: vaultDir}, capacity)
}

func NewReader(store BlockStore, capacity int) (*Reader, error) {
	dec, err := zstd.NewReader(nil)
	if err != nil {
		return nil, err
	}
	if capacity <= 0 {
		capacity = 64
	}
	return &Reader{
		store:    store,
		dec:      dec,
		offsets:  make(map[string][]uint64),
		lruList:  list.New(),
		lruMap:   make(map[blockCacheKey]*list.Element),
		capacity: capacity,
	}, nil
}

func (r *Reader) Close() {
	if r.dec != nil {
		r.dec.Close()
	}
}

func (r *Reader) getOffsets(packFile string) ([]uint64, error) {
	r.mu.Lock()
	if off, ok := r.offsets[packFile]; ok {
		r.mu.Unlock()
		return off, nil
	}
	r.mu.Unlock()

	blocksFile := strings.TrimSuffix(packFile, ".zstpack") + ".blocks.bin"
	raw, err := r.store.ReadAll("packs/" + blocksFile)
	if err != nil {
		return nil, fmt.Errorf("read blocks.bin for %s: %w", packFile, err)
	}
	if len(raw)%8 != 0 || len(raw) < 16 {
		return nil, fmt.Errorf("corrupted blocks.bin %s (len=%d)", blocksFile, len(raw))
	}
	count := len(raw) / 8
	off := make([]uint64, count)
	for i := 0; i < count; i++ {
		off[i] = binary.LittleEndian.Uint64(raw[i*8 : (i+1)*8])
	}

	r.mu.Lock()
	r.offsets[packFile] = off
	r.mu.Unlock()
	return off, nil
}

// ReadBlock returns all records in the specified compressed block (with LRU caching).
func (r *Reader) ReadBlock(packFile string, blockIdx int) ([]model.Record, error) {
	key := blockCacheKey{packFile: packFile, blockIdx: blockIdx}

	r.mu.Lock()
	if el, ok := r.lruMap[key]; ok {
		r.lruList.MoveToFront(el)
		recs := el.Value.(*cacheEntry).recs
		r.mu.Unlock()
		return recs, nil
	}
	r.mu.Unlock()

	off, err := r.getOffsets(packFile)
	if err != nil {
		return nil, err
	}
	if blockIdx < 0 || blockIdx+1 >= len(off) {
		return nil, fmt.Errorf("block index %d out of range [0, %d)", blockIdx, len(off)-1)
	}
	start := int64(off[blockIdx])
	end := int64(off[blockIdx+1])

	compressed, err := r.store.ReadRange("packs/"+packFile, start, end)
	if err != nil {
		return nil, fmt.Errorf("read range %s[%d:%d]: %w", packFile, start, end, err)
	}
	raw, err := r.dec.DecodeAll(compressed, nil)
	if err != nil {
		return nil, fmt.Errorf("zstd decompress %s block %d: %w", packFile, blockIdx, err)
	}

	recs, err := parseJSONLRecords(raw)
	if err != nil {
		return nil, err
	}

	r.mu.Lock()
	if el, ok := r.lruMap[key]; ok {
		r.lruList.MoveToFront(el)
	} else {
		el = r.lruList.PushFront(&cacheEntry{key: key, recs: recs})
		r.lruMap[key] = el
		if r.lruList.Len() > r.capacity {
			oldest := r.lruList.Back()
			if oldest != nil {
				r.lruList.Remove(oldest)
				delete(r.lruMap, oldest.Value.(*cacheEntry).key)
			}
		}
	}
	r.mu.Unlock()

	return recs, nil
}

// ReadItem fetches a single lossless record from either a sealed pack or a hot jsonl file.
func (r *Reader) ReadItem(packFile string, blockIdx, itemIdx int) (model.Record, error) {
	if blockIdx < 0 {
		// Hot file relative path (e.g. "hot/active-local.jsonl")
		raw, err := r.store.ReadAll(packFile)
		if err != nil {
			return model.Record{}, err
		}
		recs, err := parseJSONLRecords(raw)
		if err != nil {
			return model.Record{}, err
		}
		if itemIdx < 0 || itemIdx >= len(recs) {
			return model.Record{}, fmt.Errorf("hot item index %d out of range in %s", itemIdx, packFile)
		}
		return recs[itemIdx], nil
	}

	recs, err := r.ReadBlock(packFile, blockIdx)
	if err != nil {
		return model.Record{}, err
	}
	if itemIdx < 0 || itemIdx >= len(recs) {
		return model.Record{}, fmt.Errorf("item index %d out of range in %s block %d", itemIdx, packFile, blockIdx)
	}
	return recs[itemIdx], nil
}

// IterPack iterates through every block and item in a sealed pack (used during index rebuild).
func (r *Reader) IterPack(packFile string, fn func(blockIdx, itemIdx int, rec model.Record) error) error {
	off, err := r.getOffsets(packFile)
	if err != nil {
		return err
	}
	blockCount := len(off) - 1
	for b := 0; b < blockCount; b++ {
		recs, err := r.ReadBlock(packFile, b)
		if err != nil {
			return err
		}
		for i, rec := range recs {
			if err := fn(b, i, rec); err != nil {
				return err
			}
		}
	}
	return nil
}

func parseJSONLRecords(raw []byte) ([]model.Record, error) {
	var recs []model.Record
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var rec model.Record
		if err := json.Unmarshal(line, &rec); err != nil {
			return nil, err
		}
		recs = append(recs, rec)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return recs, nil
}
