package drive

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/rclone/rclone/fs"
)

// quota remembers how much of the online storage is used. The app and file
// managers ask for it all the time, and must get an answer at once, also while
// the cloud is slow or says nothing.
type quota struct {
	ask  func(context.Context) (*fs.Usage, error)
	wait time.Duration // for the first answer
	mu   sync.Mutex
	last *fs.Usage
	next time.Time     // when to ask again
	busy chan struct{} // closed when the question under way is over
}

func (q *quota) about(ctx context.Context) (*fs.Usage, error) {
	q.mu.Lock()
	if q.busy == nil && !time.Now().Before(q.next) {
		busy := make(chan struct{})
		q.busy = busy
		go func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			u, err := q.ask(ctx)
			q.mu.Lock()
			defer q.mu.Unlock()
			q.next = time.Now().Add(15 * time.Second)
			if err == nil {
				q.last, q.next = u, time.Now().Add(time.Minute)
			}
			q.busy = nil
			close(busy)
		}()
	}
	last, busy := q.last, q.busy
	q.mu.Unlock()
	if last == nil && busy != nil {
		select {
		case <-busy:
		case <-ctx.Done():
		case <-time.After(q.wait):
		}
		q.mu.Lock()
		last = q.last
		q.mu.Unlock()
	}
	if last == nil {
		return nil, errors.New("the cloud has not said yet how much is used")
	}
	return last, nil
}

// rememberQuota puts the memory in front of the cloud, for all who ask.
func (d *Drive) rememberQuota() {
	if ft := d.fs.Features(); ft.About != nil {
		q := &quota{ask: ft.About, wait: 1500 * time.Millisecond}
		ft.About = q.about
	}
}

// fillQuota tells what is known of the online storage.
func (d *Drive) fillQuota(s *Status) {
	about := d.fs.Features().About
	if about == nil {
		return
	}
	if u, err := about(context.Background()); err == nil {
		if u.Used != nil {
			s.Used = *u.Used
		}
		if u.Total != nil {
			s.Total = *u.Total
		}
	}
}
