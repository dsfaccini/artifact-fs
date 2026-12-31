package slimtree

import (
	"bytes"
	"compress/gzip"
	"io"
	"runtime"
	"sync"
)

const (
	// gzipChunkSize is the uncompressed size of each independent RFC 1952 gzip
	// member written by parallelGzip.
	gzipChunkSize = 1 << 20
	// maxGzipWorkers bounds the concurrent gzip encoders per state archive.
	maxGzipWorkers = 8
	// initialGzipBufCap keeps small archives from allocating a full chunk.
	initialGzipBufCap = 32 * 1024
)

type gzipJob struct {
	in     []byte
	result chan gzipResult
}

type gzipResult struct {
	out *bytes.Buffer
	err error
}

// parallelGzip compresses each gzipChunkSize block of input as an independent
// RFC 1952 gzip member on up to maxGzipWorkers goroutines and writes members
// in input order. Standard gzip readers concatenate members transparently
// (RFC 1952, section 2.2). Input that fits in one chunk compresses
// synchronously on Close without spawning workers.
//
// Callers must call Close on normal completion and defer Abort so any early
// error cancels and joins all worker and writer goroutines before returning.
type parallelGzip struct {
	w          io.Writer
	level      int
	chunkSize  int
	maxWorkers int

	buf     []byte
	started bool
	closed  bool

	jobs    chan gzipJob
	order   chan chan gzipResult
	inPool  chan []byte
	outPool chan *bytes.Buffer

	stop     chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup

	mu  sync.Mutex
	err error
}

func newParallelGzip(w io.Writer, level int) *parallelGzip {
	return &parallelGzip{
		w:          w,
		level:      level,
		chunkSize:  gzipChunkSize,
		maxWorkers: maxGzipWorkers,
	}
}

func (p *parallelGzip) writeErr() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.err
}

func (p *parallelGzip) fail(err error) {
	if err == nil {
		return
	}
	p.mu.Lock()
	if p.err == nil {
		p.err = err
	}
	p.mu.Unlock()
	p.cancel()
}

func (p *parallelGzip) cancel() {
	if p.stop != nil {
		p.stopOnce.Do(func() { close(p.stop) })
	}
}

func (p *parallelGzip) start() {
	if p.started {
		return
	}
	p.started = true
	workers := max(1, min(p.maxWorkers, runtime.GOMAXPROCS(0)))
	p.stop = make(chan struct{})
	p.order = make(chan chan gzipResult, workers)
	// Capacity workers+1 matches the maximum jobs in flight after order
	// reserves a slot: at most workers queued in order plus one the writer
	// waits on.
	p.jobs = make(chan gzipJob, workers+1)
	p.inPool = make(chan []byte, workers+1)
	p.outPool = make(chan *bytes.Buffer, workers+1)

	p.wg.Go(p.writer)
	for range workers {
		p.wg.Go(p.worker)
	}
}

func (p *parallelGzip) worker() {
	var gz *gzip.Writer
	for {
		select {
		case <-p.stop:
			return
		default:
		}
		select {
		case <-p.stop:
			return
		case job, ok := <-p.jobs:
			if !ok {
				return
			}
			var out *bytes.Buffer
			select {
			case out = <-p.outPool:
				out.Reset()
			default:
				out = new(bytes.Buffer)
			}
			var err error
			if gz == nil {
				gz, err = gzip.NewWriterLevel(out, p.level)
			} else {
				gz.Reset(out)
			}
			if err == nil {
				if _, err = gz.Write(job.in); err == nil {
					err = gz.Close()
				}
			}
			if cap(job.in) == p.chunkSize {
				select {
				case p.inPool <- job.in[:0]:
				default:
				}
			}
			job.result <- gzipResult{out: out, err: err}
		}
	}
}

func (p *parallelGzip) writer() {
	for {
		select {
		case <-p.stop:
			return
		case resCh, ok := <-p.order:
			if !ok {
				return
			}
			var res gzipResult
			select {
			case <-p.stop:
				return
			case res = <-resCh:
			}
			if res.err != nil {
				p.fail(res.err)
				return
			}
			if _, err := p.w.Write(res.out.Bytes()); err != nil {
				p.fail(err)
				return
			}
			res.out.Reset()
			select {
			case p.outPool <- res.out:
			default:
			}
		}
	}
}

func (p *parallelGzip) acquireInBuf() []byte {
	if p.inPool != nil {
		select {
		case b := <-p.inPool:
			return b[:0]
		default:
		}
	}
	return make([]byte, 0, p.chunkSize)
}

func (p *parallelGzip) submit(in []byte) error {
	p.start()
	select {
	case <-p.stop:
		return p.writeErr()
	default:
	}
	resCh := make(chan gzipResult, 1)
	select {
	case <-p.stop:
		return p.writeErr()
	case p.order <- resCh:
	}
	select {
	case <-p.stop:
		return p.writeErr()
	case p.jobs <- gzipJob{in: in, result: resCh}:
	}
	return nil
}

func (p *parallelGzip) Write(b []byte) (int, error) {
	if p.closed {
		if err := p.writeErr(); err != nil {
			return 0, err
		}
		return 0, io.ErrClosedPipe
	}
	if err := p.writeErr(); err != nil {
		return 0, err
	}
	total := len(b)
	for len(b) > 0 {
		if len(p.buf) == p.chunkSize {
			if err := p.submit(p.buf); err != nil {
				return total - len(b), err
			}
			p.buf = nil
		}
		n := min(len(b), p.chunkSize-len(p.buf))
		if p.buf == nil {
			if p.started {
				p.buf = p.acquireInBuf()
			} else {
				p.buf = make([]byte, 0, min(max(n, initialGzipBufCap), p.chunkSize))
			}
		} else if cap(p.buf) < len(p.buf)+n {
			newCap := min(max(cap(p.buf)*2, len(p.buf)+n), p.chunkSize)
			grown := make([]byte, len(p.buf), newCap)
			copy(grown, p.buf)
			p.buf = grown
		}
		p.buf = append(p.buf, b[:n]...)
		b = b[n:]
	}
	return total, p.writeErr()
}

// Close flushes remaining buffered bytes, waits for all background workers
// and the writer goroutine to finish, and returns the first write or
// compression error.
func (p *parallelGzip) Close() error {
	if p.closed {
		return p.writeErr()
	}
	p.closed = true
	if !p.started {
		gz, err := gzip.NewWriterLevel(p.w, p.level)
		if err != nil {
			p.fail(err)
			return err
		}
		if len(p.buf) > 0 {
			if _, err := gz.Write(p.buf); err != nil {
				_ = gz.Close()
				p.fail(err)
				return err
			}
		}
		if err := gz.Close(); err != nil {
			p.fail(err)
			return err
		}
		return nil
	}
	if len(p.buf) > 0 {
		_ = p.submit(p.buf)
		p.buf = nil
	}
	close(p.jobs)
	close(p.order)
	p.wg.Wait()
	return p.writeErr()
}

// Abort cancels any in-flight compression and waits for every spawned
// goroutine to exit. Calling Abort after Close is a no-op.
func (p *parallelGzip) Abort() {
	if p.closed {
		return
	}
	p.closed = true
	if !p.started {
		return
	}
	p.cancel()
	close(p.jobs)
	close(p.order)
	p.wg.Wait()
}
