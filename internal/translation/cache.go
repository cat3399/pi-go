package translation

import (
	"container/list"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"

	"github.com/cat3399/pi-go/internal/fileio"
)

const (
	defaultCacheMaxEntries = 256
	defaultCacheMaxBytes   = 4 << 20
)

type cacheEntry struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// Cache is a bounded LRU display-translation cache persisted separately from session transcripts.
type Cache struct {
	path       string
	maxEntries int
	maxBytes   int

	mu     sync.Mutex
	loaded bool
	bytes  int
	order  *list.List
	items  map[string]*list.Element
}

func NewCache(path string, maxEntries, maxBytes int) *Cache {
	if maxEntries <= 0 {
		maxEntries = defaultCacheMaxEntries
	}
	if maxBytes <= 0 {
		maxBytes = defaultCacheMaxBytes
	}
	return &Cache{
		path:       path,
		maxEntries: maxEntries,
		maxBytes:   maxBytes,
		order:      list.New(),
		items:      make(map[string]*list.Element),
	}
}

func (c *Cache) ensureLoadedLocked() {
	if c.loaded {
		return
	}
	c.loaded = true
	if c.path == "" {
		return
	}
	data, err := os.ReadFile(c.path)
	if err != nil || len(data) == 0 {
		return
	}
	var entries []cacheEntry
	if err := json.Unmarshal(data, &entries); err != nil {
		return
	}
	// Entries are stored oldest-to-newest so inserting in order preserves recency.
	for _, entry := range entries {
		if entry.Key == "" || entry.Value == "" {
			continue
		}
		c.insertLocked(entry.Key, entry.Value)
	}
}

func entrySize(entry cacheEntry) int {
	return len(entry.Key) + len(entry.Value)
}

func (c *Cache) insertLocked(key, value string) {
	if elem, ok := c.items[key]; ok {
		prev := elem.Value.(cacheEntry)
		c.bytes -= entrySize(prev)
		updated := cacheEntry{Key: key, Value: value}
		elem.Value = updated
		c.bytes += entrySize(updated)
		c.order.MoveToFront(elem)
	} else {
		entry := cacheEntry{Key: key, Value: value}
		if entrySize(entry) > c.maxBytes {
			return
		}
		elem := c.order.PushFront(entry)
		c.items[key] = elem
		c.bytes += entrySize(entry)
	}
	for c.order.Len() > c.maxEntries || c.bytes > c.maxBytes {
		oldest := c.order.Back()
		if oldest == nil {
			break
		}
		entry := oldest.Value.(cacheEntry)
		c.order.Remove(oldest)
		delete(c.items, entry.Key)
		c.bytes -= entrySize(entry)
	}
}

func (c *Cache) Get(key string) (string, bool) {
	if c == nil || key == "" {
		return "", false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureLoadedLocked()
	elem, ok := c.items[key]
	if !ok {
		return "", false
	}
	c.order.MoveToFront(elem)
	return elem.Value.(cacheEntry).Value, true
}

func (c *Cache) Put(key, value string) {
	if c == nil || key == "" || value == "" {
		return
	}
	c.mu.Lock()
	c.ensureLoadedLocked()
	c.insertLocked(key, value)
	snapshot := make([]cacheEntry, 0, c.order.Len())
	for elem := c.order.Back(); elem != nil; elem = elem.Prev() {
		snapshot = append(snapshot, elem.Value.(cacheEntry))
	}
	path := c.path
	c.mu.Unlock()

	if path == "" {
		return
	}
	data, err := json.Marshal(snapshot)
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return
	}
	_ = fileio.WritePrivate(path, data)
}
