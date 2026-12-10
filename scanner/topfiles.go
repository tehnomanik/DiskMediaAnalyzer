package scanner

import "sort"

// TopFilesLimit is the default maximum number of largest files tracked per scan.
const TopFilesLimit = 100

// TopFilesTracker maintains the canonical top-N largest files under the total order
// (Size DESC, Path ASC), guaranteeing deterministic results across parallel workers.
type TopFilesTracker struct {
	items   []TopFile
	limit   int
	minSize int64
	minPath string
	sorted  bool
}

// Init prepares the tracker for up to limit entries.
func (t *TopFilesTracker) Init(limit int) {
	if limit <= 0 {
		limit = TopFilesLimit
	}
	t.limit = limit
	t.items = make([]TopFile, 0, limit)
	t.minSize = 0
	t.minPath = ""
	t.sorted = false
}

// IsFull reports whether the tracker already holds limit entries.
func (t *TopFilesTracker) IsFull() bool {
	return len(t.items) >= t.limit
}

// MinSize returns the size of the smallest entry currently in the tracker (0 if not full).
func (t *TopFilesTracker) MinSize() int64 {
	if len(t.items) < t.limit {
		return 0
	}
	return t.minSize
}

// MayQualify is a zero-allocation fast filter. Callers should only allocate full
// file paths and invoke TryInsert when MayQualify returns true.
func (t *TopFilesTracker) MayQualify(size int64) bool {
	return len(t.items) < t.limit || size >= t.minSize
}

func topFileBetter(a, b TopFile) bool {
	if a.Size != b.Size {
		return a.Size > b.Size
	}
	return a.Path < b.Path
}

// TryInsert inserts the candidate if it beats the current worst entry under (Size DESC, Path ASC).
func (t *TopFilesTracker) TryInsert(name, path, ext string, size int64) {
	if t.limit == 0 {
		t.Init(TopFilesLimit)
	}
	if len(t.items) < t.limit {
		t.items = append(t.items, TopFile{
			Name:      name,
			Path:      path,
			Size:      size,
			Extension: ext,
		})
		t.sorted = false
		if len(t.items) == t.limit {
			sort.Slice(t.items, func(i, j int) bool {
				return topFileBetter(t.items[i], t.items[j])
			})
			t.sorted = true
			last := t.items[t.limit-1]
			t.minSize = last.Size
			t.minPath = last.Path
		}
		return
	}

	if size < t.minSize || (size == t.minSize && path >= t.minPath) {
		return
	}

	item := TopFile{
		Name:      name,
		Path:      path,
		Size:      size,
		Extension: ext,
	}
	t.items[t.limit-1] = item
	for i := t.limit - 1; i > 0; i-- {
		if topFileBetter(t.items[i], t.items[i-1]) {
			t.items[i], t.items[i-1] = t.items[i-1], t.items[i]
		} else {
			break
		}
	}
	last := t.items[t.limit-1]
	t.minSize = last.Size
	t.minPath = last.Path
}

// Merge merges all entries from other into t, preserving the exact total order.
func (t *TopFilesTracker) Merge(other *TopFilesTracker) {
	if other == nil || len(other.items) == 0 {
		return
	}
	for i := range other.items {
		it := &other.items[i]
		if t.MayQualify(it.Size) {
			t.TryInsert(it.Name, it.Path, it.Extension, it.Size)
		}
	}
}

// Items returns the tracked top files sorted by (Size DESC, Path ASC).
func (t *TopFilesTracker) Items() []TopFile {
	if len(t.items) == 0 {
		return nil
	}
	if !t.sorted {
		sort.Slice(t.items, func(i, j int) bool {
			return topFileBetter(t.items[i], t.items[j])
		})
		t.sorted = true
	}
	out := make([]TopFile, len(t.items))
	copy(out, t.items)
	return out
}
