package worker

import (
	"errors"
	"io"
	"time"
)

var errWindows = errors.New("peerpulse work is not supported on Windows")

// Proc is not available on Windows.
type Proc struct{}

func Start(argv, env []string, dir string, stdin io.Reader, stdout, stderr io.Writer) (*Proc, error) {
	return nil, errWindows
}
func (p *Proc) PGID() int                          { return 0 }
func (p *Proc) Wait() error                        { return errWindows }
func (p *Proc) Stop(grace time.Duration)           {}
func (p *Proc) Survivors() bool                    { return false }
func KillGroup(pgid int)                           {}
func KillRun(runID string) (killed int, err error) { return 0, errWindows }
func KillRunGroup(runID string, pgid int) error    { return errWindows }
