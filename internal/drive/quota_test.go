package drive

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
)

func TestQuotaAnswersAtOnce(t *testing.T) {
	used, asked, answer := int64(7), 0, make(chan error)
	q := &quota{wait: 30 * time.Millisecond, ask: func(context.Context) (*fs.Usage, error) {
		asked++
		if err := <-answer; err != nil {
			return nil, err
		}
		return &fs.Usage{Used: &used}, nil
	}}
	get := func() (*fs.Usage, error) {
		t.Helper()
		began := time.Now()
		u, err := q.about(context.Background())
		if took := time.Since(began); took > 500*time.Millisecond {
			t.Fatal("waited", took)
		}
		return u, err
	}
	for range 3 { // a cloud that says nothing
		if _, err := get(); err == nil {
			t.Fatal("made up an answer")
		}
	}
	answer <- nil
	time.Sleep(20 * time.Millisecond)
	if u, err := get(); err != nil || *u.Used != 7 || asked != 1 {
		t.Fatal(u, err, asked)
	}
	q.next = time.Time{} // old by now, and the cloud is silent again
	if u, err := get(); err != nil || *u.Used != 7 {
		t.Fatal(u, err)
	}
	answer <- errors.New("no")
	time.Sleep(20 * time.Millisecond)
	if u, err := get(); err != nil || *u.Used != 7 || asked != 2 {
		t.Fatal("forgotten, or asked again too soon", u, err, asked)
	}
}
