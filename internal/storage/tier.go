package storage

import (
	"bufio"
	"container/list"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

type dataFile struct {
	id       int
	path     string
	f        *os.File
	size     int64
	minStart int64
}

type pageRef struct {
	file   *dataFile
	off    int64
	length int32
	start  int64
	every  int64
	n      int32
	kind   byte
	first  int64
	last   int64
}

type tier struct {
	idx        int
	every      int64 // 0 for tier 0 (per-series)
	pagePoints int
	maxBytes   int64
	fileMax    int64
	dir        string

	mu     sync.RWMutex
	index  map[string][]pageRef
	files  []*dataFile
	nextID int
	total  int64
}

func openTier(dir string, idx int, every int64, pagePoints int, maxBytes int64) (*tier, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	t := &tier{idx: idx, every: every, pagePoints: pagePoints, maxBytes: maxBytes, dir: dir, index: map[string][]pageRef{}}
	t.fileMax = maxBytes / 8
	if t.fileMax < 1<<20 {
		t.fileMax = 1 << 20
	}
	if t.fileMax > 128<<20 {
		t.fileMax = 128 << 20
	}
	names, _ := filepath.Glob(filepath.Join(dir, "data-*.vdb"))
	sort.Strings(names)
	for _, name := range names {
		var id int
		if _, err := fmt.Sscanf(filepath.Base(name), "data-%06d.vdb", &id); err != nil {
			continue
		}
		df, err := t.loadFile(name, id)
		if err != nil {
			log.Printf("storage: skipping %s: %v", name, err)
			continue
		}
		t.files = append(t.files, df)
		t.total += df.size
		if id >= t.nextID {
			t.nextID = id + 1
		}
	}
	for k := range t.index {
		refs := t.index[k]
		sort.SliceStable(refs, func(i, j int) bool { return refs[i].start < refs[j].start })
	}
	t.enforce()
	return t, nil
}

func (t *tier) loadFile(path string, id int) (*dataFile, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	df := &dataFile{id: id, path: path, f: f}
	br := bufio.NewReaderSize(f, 1<<20)
	var off int64
	for {
		h, hl, err := readHeader(br)
		if err != nil {
			if err != io.EOF {
				log.Printf("storage: %s: truncating at %d (%v)", filepath.Base(path), off, err)
				f.Truncate(off)
			}
			break
		}
		if _, err := br.Discard(h.plen + 4); err != nil {
			log.Printf("storage: %s: truncating partial record at %d", filepath.Base(path), off)
			f.Truncate(off)
			break
		}
		length := int32(hl + h.plen + 4)
		ref := pageRef{file: df, off: off, length: length, start: h.start, every: h.every, n: int32(h.n), kind: h.kind, first: h.first, last: h.last}
		t.index[h.key] = append(t.index[h.key], ref)
		if df.minStart == 0 || (h.first != 0 && h.first < df.minStart) {
			df.minStart = h.first
		}
		off += int64(length)
	}
	df.size = off
	return df, nil
}

func (t *tier) rotate() error {
	path := filepath.Join(t.dir, fmt.Sprintf("data-%06d.vdb", t.nextID))
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	t.files = append(t.files, &dataFile{id: t.nextID, path: path, f: f})
	t.nextID++
	return nil
}

func (t *tier) write(key string, p *page) error {
	rec := encodeRecord(key, p)
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.files) == 0 || t.files[len(t.files)-1].size >= t.fileMax {
		if err := t.rotate(); err != nil {
			return err
		}
	}
	df := t.files[len(t.files)-1]
	if _, err := df.f.WriteAt(rec, df.size); err != nil {
		return err
	}
	ref := pageRef{file: df, off: df.size, length: int32(len(rec)), start: p.start, every: p.every, n: int32(p.n), kind: p.kind, first: p.first, last: p.last}
	df.size += int64(len(rec))
	t.total += int64(len(rec))
	if df.minStart == 0 || (p.first != 0 && p.first < df.minStart) {
		df.minStart = p.first
	}
	refs := append(t.index[key], ref)
	for i := len(refs) - 1; i > 0 && refs[i].start < refs[i-1].start; i-- {
		refs[i], refs[i-1] = refs[i-1], refs[i]
	}
	t.index[key] = refs
	t.enforce()
	return nil
}

// enforce deletes the oldest data files while over the size budget. Caller holds mu.
func (t *tier) enforce() {
	for t.total > t.maxBytes && len(t.files) > 1 {
		old := t.files[0]
		t.files = t.files[1:]
		t.total -= old.size
		old.f.Close()
		os.Remove(old.path)
		for k, refs := range t.index {
			n := 0
			for _, r := range refs {
				if r.file != old {
					refs[n] = r
					n++
				}
			}
			if n == 0 {
				delete(t.index, k)
			} else {
				t.index[k] = refs[:n]
			}
		}
	}
}

func (t *tier) refs(key string, after, before int64) []pageRef {
	t.mu.RLock()
	defer t.mu.RUnlock()
	var out []pageRef
	for _, r := range t.index[key] {
		if r.last <= after || r.first > before || r.first == 0 {
			continue
		}
		out = append(out, r)
	}
	return out
}

// bounds returns first/last stored times for key on disk.
func (t *tier) bounds(key string) (first, last, every int64) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	for _, r := range t.index[key] {
		if r.first == 0 {
			continue
		}
		if first == 0 || r.first < first {
			first = r.first
		}
		if r.last > last {
			last = r.last
		}
		every = r.every
	}
	return
}

func (t *tier) oldest() int64 {
	t.mu.RLock()
	defer t.mu.RUnlock()
	var m int64
	for _, f := range t.files {
		if f.minStart != 0 && (m == 0 || f.minStart < m) {
			m = f.minStart
		}
	}
	return m
}

func (t *tier) keys(prefix string) []string {
	t.mu.RLock()
	defer t.mu.RUnlock()
	var out []string
	for k := range t.index {
		if strings.HasPrefix(k, prefix) {
			out = append(out, k)
		}
	}
	return out
}

func (t *tier) close() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, f := range t.files {
		f.f.Sync()
		f.f.Close()
	}
}

// ---- page cache ----

type cacheKey struct {
	tier int
	file int
	off  int64
}

type pageCache struct {
	mu    sync.Mutex
	max   int
	ll    *list.List
	items map[cacheKey]*list.Element
}

type cacheEntry struct {
	k cacheKey
	p *page
}

func newPageCache(max int) *pageCache {
	return &pageCache{max: max, ll: list.New(), items: map[cacheKey]*list.Element{}}
}

func (c *pageCache) get(k cacheKey) *page {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.items[k]; ok {
		c.ll.MoveToFront(e)
		return e.Value.(*cacheEntry).p
	}
	return nil
}

func (c *pageCache) put(k cacheKey, p *page) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.items[k]; ok {
		c.ll.MoveToFront(e)
		return
	}
	c.items[k] = c.ll.PushFront(&cacheEntry{k, p})
	for c.ll.Len() > c.max {
		e := c.ll.Back()
		c.ll.Remove(e)
		delete(c.items, e.Value.(*cacheEntry).k)
	}
}
