package bootstrap

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestDecisionMatrix(t *testing.T) {
	cases := []struct {
		mode string
		s    State
		want Action
		fail bool
	}{{"restore", State{Marker: &Marker{User: "zen"}, Backups: true, Replica: true}, Restore, false}, {"restore", State{}, "", true}, {"migrate", State{Bootstrap: true}, Migrate, false}, {"install", State{}, Install, false}, {"install", State{Bootstrap: true}, "", true}, {"migrate", State{Backups: true}, "", true}}
	for _, c := range cases {
		a, e := Decide(c.mode, c.s)
		if (e != nil) != c.fail || a != c.want {
			t.Errorf("Decide(%s) = %s,%v", c.mode, a, e)
		}
	}
}
func TestRetryCountAndBackoff(t *testing.T) {
	n := 0
	e := Retry(context.Background(), 2, time.Millisecond, func(context.Context) error { n++; return errors.New("retry") })
	if e == nil || n != 3 {
		t.Fatalf("calls=%d err=%v", n, e)
	}
}
func TestMarkerConflict(t *testing.T) {
	_, e := Decide("restore", State{Marker: &Marker{User: "zen"}, Backups: false, Replica: true})
	if !errors.Is(e, ErrConflict) {
		t.Fatal(e)
	}
}
