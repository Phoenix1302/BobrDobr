package wsshim

import (
	"fmt"
	"strings"
	"sync"
	"time"
)

// Authentication and the WS loop run concurrently. Record only fixed event
// names on one clock, then emit one bounded line outside the writer path.
type startupTrace struct {
	mu    sync.Mutex
	start time.Time
	line  strings.Builder
	count int
}

func (s *Shim) BeginStartupTrace() {
	s.startupTrace.Store(&startupTrace{start: time.Now()})
}

// MarkStartup accepts static labels only, never request or frame fields.
func (s *Shim) MarkStartup(label string) {
	if s == nil {
		return
	}
	t := s.startupTrace.Load()
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.count >= 96 {
		return
	}
	fmt.Fprintf(&t.line, " %s=%d", label, time.Since(t.start).Milliseconds())
	t.count++
	if t.count == 96 {
		t.line.WriteString(" [limit]")
	}
}

func (s *Shim) EndStartupTrace() {
	t := s.startupTrace.Swap(nil)
	if t == nil {
		return
	}
	t.mu.Lock()
	line := t.line.String()
	t.mu.Unlock()
	s.log("INFO", "Auth timeline (ms):"+line)
}
