package collector

import "github.com/prometheus/procfs"

// procSource abstracts access to a proc filesystem so that the collection loop can
// be driven from a synthetic /proc tree in tests (see fixture_test.go).
//
// Production uses realSource, which is a thin wrapper around procfs.FS. Keeping the
// seam this small (two methods) is deliberate: procfs already parses arbitrary
// directories, so a fixture tree is enough to exercise every code path except
// Executable() and FileDescriptorTargets(), which need a real Linux /proc.
type procSource interface {
	FS() procfs.FS
	AllProcs() ([]procfs.Proc, error)
}

// realSource is the production procSource.
type realSource struct{ fs procfs.FS }

func newRealSource(path string) (*realSource, error) {
	fs, err := procfs.NewFS(path)
	if err != nil {
		return nil, err
	}
	return &realSource{fs: fs}, nil
}

func (r *realSource) FS() procfs.FS                    { return r.fs }
func (r *realSource) AllProcs() ([]procfs.Proc, error) { return r.fs.AllProcs() }

// countingSource records how often each read is performed. Benchmarks use it to
// assert that the scrape path (Collect) touches /proc zero times.
type countingSource struct {
	inner procSource
	reads int
}

func (c *countingSource) FS() procfs.FS { return c.inner.FS() }
func (c *countingSource) AllProcs() ([]procfs.Proc, error) {
	c.reads++
	return c.inner.AllProcs()
}
