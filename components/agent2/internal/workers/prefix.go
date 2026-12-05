package workers

import (
	"bytes"
	"io"
	"sync"
)

// PrefixWriter writes complete lines to W, each prefixed with Prefix, so the
// output of parallel workers stays readable. Partial lines are buffered.
type PrefixWriter struct {
	W      io.Writer
	Prefix string
	Mu     *sync.Mutex // shared by all writers to W
	buf    []byte
	mu     sync.Mutex
}

func (p *PrefixWriter) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.buf = append(p.buf, b...)
	for {
		i := bytes.IndexByte(p.buf, '\n')
		if i < 0 {
			break
		}
		p.emit(p.buf[:i+1])
		p.buf = p.buf[i+1:]
	}
	if len(p.buf) > 4096 { // very long line: flush it anyway
		p.emit(append(p.buf, '\n'))
		p.buf = nil
	}
	return len(b), nil
}

func (p *PrefixWriter) emit(line []byte) {
	if p.Mu != nil {
		p.Mu.Lock()
		defer p.Mu.Unlock()
	}
	_, _ = io.WriteString(p.W, p.Prefix)
	_, _ = p.W.Write(line)
}
