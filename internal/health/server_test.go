package health

import (
	"net/http/httptest"
	"testing"
)

func TestHealthStates(t *testing.T) {
	s, e := New("http://127.0.0.1:12345")
	if e != nil {
		t.Fatal(e)
	}
	for _, tc := range []struct {
		state State
		ready int
		live  int
	}{{Starting, 503, 200}, {Installing, 200, 200}, {Running, 200, 200}, {Maintenance, 503, 200}, {Stopping, 503, 200}} {
		s.SetState(tc.state)
		for _, p := range []struct {
			path string
			want int
		}{{"/health/live", tc.live}, {"/health/ready", tc.ready}} {
			r := httptest.NewRecorder()
			s.Handler().ServeHTTP(r, httptest.NewRequest("GET", p.path, nil))
			if r.Code != p.want {
				t.Errorf("%s state %v: got %d", p.path, tc.state, r.Code)
			}
		}
	}
}
