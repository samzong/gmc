package worktree

import (
	"math"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"

	"golang.org/x/sys/unix"
)

const (
	darwinBulkBufferBytes    = 16 * 1024
	darwinMaxBulkRecordBytes = 1200
)

type bulkRoot struct {
	bytes      atomic.Uint64
	failed     atomic.Bool
	hardlinkMu sync.Mutex
	seen       map[fileID]struct{}
	errMu      sync.Mutex
	err        error
}

func (r *bulkRoot) setErr(err error) {
	if err == nil {
		return
	}
	r.errMu.Lock()
	if r.err == nil {
		r.err = err
		r.failed.Store(true)
	}
	r.errMu.Unlock()
}

func (r *bulkRoot) addBytes(delta uint64) error {
	if delta == 0 {
		return nil
	}
	for {
		old := r.bytes.Load()
		if delta > math.MaxUint64-old {
			return errAllocatedOverflow
		}
		if r.bytes.CompareAndSwap(old, old+delta) {
			return nil
		}
	}
}

func (r *bulkRoot) addHardlink(entry allocatedEntry) error {
	r.hardlinkMu.Lock()
	if _, ok := r.seen[entry.id]; ok {
		r.hardlinkMu.Unlock()
		return nil
	}
	r.seen[entry.id] = struct{}{}
	r.hardlinkMu.Unlock()
	return r.addBytes(entry.bytes)
}

type bulkParent struct {
	fd    int
	refs  atomic.Int64
	slots chan struct{}
}

func (p *bulkParent) release() {
	if p != nil && p.refs.Add(-1) == 0 {
		_ = unix.Close(p.fd)
		<-p.slots
	}
}

type bulkJob struct {
	path        string
	name        string
	parent      *bulkParent
	root        int
	expected    uint32
	hasExpected bool
	top         bool
}

type bulkScan struct {
	mu      sync.Mutex
	ready   *sync.Cond
	jobs    []bulkJob
	pending int
	roots   []bulkRoot
	slots   chan struct{}
}

func darwinDiskUsageWorkers() int {
	return diskUsageWorkers
}

func darwinFDBudget() int {
	var rlim unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &rlim); err != nil {
		return 64
	}
	budget := min(rlim.Cur/4, 512)
	return max(32, int(budget))
}

func measureAllocated(root string) (uint64, error) {
	result := measureAllocatedPaths([]string{root})[0]
	return result.Bytes, result.Err
}

func measureAllocatedPaths(paths []string) []AllocatedSize {
	results := make([]AllocatedSize, len(paths))
	if len(paths) == 0 {
		return results
	}
	s := &bulkScan{
		roots: make([]bulkRoot, len(paths)),
		slots: make(chan struct{}, darwinFDBudget()),
	}
	s.ready = sync.NewCond(&s.mu)
	for i, path := range paths {
		results[i].Path = path
		clean := filepath.Clean(path)
		info, err := os.Lstat(clean)
		if err != nil {
			s.roots[i].setErr(err)
			continue
		}
		entry, err := statAllocated(clean, info)
		if err != nil {
			s.roots[i].setErr(err)
			continue
		}
		s.roots[i].bytes.Store(entry.bytes)
		s.roots[i].seen = make(map[fileID]struct{})
		if info.IsDir() {
			s.jobs = append(s.jobs, bulkJob{path: clean, root: i, top: true})
			s.pending++
		}
	}
	var workers sync.WaitGroup
	for range darwinDiskUsageWorkers() {
		workers.Go(s.worker)
	}
	workers.Wait()
	for i := range results {
		if s.roots[i].failed.Load() {
			results[i].Bytes, results[i].Err = measureAllocatedWalk(paths[i])
		} else {
			results[i].Bytes = s.roots[i].bytes.Load()
		}
	}
	return results
}

func (s *bulkScan) nextJob(holding bool, children []bulkJob) (bulkJob, bool) {
	s.mu.Lock()
	if len(children) > 0 {
		s.jobs = append(s.jobs, children...)
		s.pending += len(children)
	}
	if holding {
		s.pending--
		if s.pending == 0 {
			s.ready.Broadcast()
			s.mu.Unlock()
			return bulkJob{}, false
		}
	}
	if len(children) > 1 {
		s.ready.Broadcast()
	} else if len(children) == 1 && len(s.jobs) > 1 {
		s.ready.Signal()
	}
	for len(s.jobs) == 0 && s.pending != 0 {
		s.ready.Wait()
	}
	if s.pending == 0 {
		s.mu.Unlock()
		return bulkJob{}, false
	}
	i := len(s.jobs) - 1
	job := s.jobs[i]
	s.jobs[i] = bulkJob{}
	s.jobs = s.jobs[:i]
	s.mu.Unlock()
	return job, true
}

func (s *bulkScan) worker() {
	buffer := make([]byte, darwinBulkBufferBytes)
	holding := false
	var pendingChildren []bulkJob
	for {
		job, ok := s.nextJob(holding, pendingChildren)
		pendingChildren = nil
		if !ok {
			return
		}
		holding = true
		if s.roots[job.root].failed.Load() {
			job.parent.release()
			continue
		}
		children, err := s.scanDirectory(job, buffer)
		if err != nil {
			for _, child := range children {
				child.parent.release()
			}
			s.roots[job.root].setErr(err)
			continue
		}
		pendingChildren = children
	}
}

func statAllocatedUnix(st *unix.Stat_t) (allocatedEntry, bool, error) {
	if st.Blocks < 0 || uint64(st.Blocks) > math.MaxUint64/512 {
		return allocatedEntry{}, false, errAllocatedOverflow
	}
	isDir := st.Mode&unix.S_IFMT == unix.S_IFDIR
	return allocatedEntry{
		bytes:     uint64(st.Blocks) * 512,
		id:        fileID{volume: deviceID(st.Dev), index: [2]uint64{0, st.Ino}},
		hardlinks: st.Nlink > 1 && !isDir,
	}, isDir, nil
}

func (s *bulkScan) scanDirectory(job bulkJob, buffer []byte) ([]bulkJob, error) {
	flags := unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	var (
		fd  int
		err error
	)
	if job.parent != nil {
		fd, err = unix.Openat(job.parent.fd, job.name, flags, 0)
		job.parent.release()
	} else {
		fd, err = unix.Open(job.path, flags, 0)
	}
	if err != nil {
		return nil, err
	}
	if job.hasExpected && job.expected == 0 {
		_ = unix.Close(fd)
		return nil, nil
	}
	var parent *bulkParent
	select {
	case s.slots <- struct{}{}:
		parent = &bulkParent{fd: fd, slots: s.slots}
		parent.refs.Store(1)
		defer parent.release()
	default:
		defer func() { _ = unix.Close(fd) }()
	}
	var (
		total       uint64
		children    []bulkJob
		seenEntries uint32
	)
	for {
		count, err := readBulkAttributes(fd, buffer)
		if err != nil {
			return children, err
		}
		if count == 0 {
			if err := s.roots[job.root].addBytes(total); err != nil {
				return children, err
			}
			return children, nil
		}
		remaining := buffer
		for range count {
			entry, rest, err := parseBulkEntry(remaining)
			if err != nil {
				return children, err
			}
			remaining = rest
			if job.top && (entry.name == ".git" || entry.name == ".bare") {
				continue
			}
			if entry.err != nil {
				return children, entry.err
			}
			if entry.fallback {
				var st unix.Stat_t
				if err := unix.Fstatat(fd, entry.name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
					return children, err
				}
				allocated, isDir, err := statAllocatedUnix(&st)
				if err != nil {
					return children, err
				}
				entry.allocated = allocated
				entry.directory = isDir
				entry.hasDirCnt = false
			}
			if entry.allocated.hardlinks {
				if err := s.roots[job.root].addHardlink(entry.allocated); err != nil {
					return children, err
				}
			} else {
				if entry.allocated.bytes > math.MaxUint64-total {
					return children, errAllocatedOverflow
				}
				total += entry.allocated.bytes
			}
			if entry.directory {
				child := bulkJob{
					path:        filepath.Join(job.path, entry.name),
					name:        entry.name,
					parent:      parent,
					root:        job.root,
					expected:    entry.dirEntries,
					hasExpected: entry.hasDirCnt,
				}
				if parent != nil {
					parent.refs.Add(1)
				}
				children = append(children, child)
			}
		}
		seenEntries += uint32(count)
		consumed := len(buffer) - len(remaining)
		if job.hasExpected && seenEntries == job.expected && len(buffer)-consumed >= darwinMaxBulkRecordBytes {
			if err := s.roots[job.root].addBytes(total); err != nil {
				return children, err
			}
			return children, nil
		}
	}
}
