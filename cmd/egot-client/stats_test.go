package main

import (
	"sync"
	"testing"
	"time"
)

func TestConcurrentStats(t *testing.T) {
	sc := newStatsCollector()
	var wg sync.WaitGroup
	for i := range 100 {
		wg.Go(func() {
			if i < 94 {
				sc.record("POST", "/mup/abc/mr", 201, 2*time.Millisecond, 50, 0)
			} else {
				sc.record("POST", "/mup/def/mr", 500, 200*time.Millisecond+time.Nanosecond, 50, 20)
			}
		})
	}
	wg.Wait()
	s := sc.drain()
	ep := s.Endpoints["POST /mup/{mup_id}/mr"]
	if len(s.Endpoints) != 1 || ep == nil || ep.Requests != 100 || ep.Errors != 6 ||
		ep.Histogram[2000] != 94 || ep.Histogram[201000] != 6 ||
		s.MaxMS != 200.000001 || s.RequestBytes != 5000 || s.ResponseBytes != 120 ||
		s.TotalRequests != 100 || s.ErrorCount != 6 || s.Histogram[2000] != 94 {
		t.Fatalf("unexpected stats %+v %+v", s, ep)
	}
	if sc.drain().TotalRequests != 0 {
		t.Fatal("stats were not reset")
	}
}
