package ap

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestFetchObject_ConcurrentCallsShareOneRequest(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		time.Sleep(100 * time.Millisecond) // hold the request open so callers overlap
		w.Write([]byte(`{"id":"x","type":"Note"}`))
	}))
	defer srv.Close()

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			obj, err := FetchObject(context.Background(), srv.URL+"/obj")
			if err != nil || obj["id"] != "x" {
				t.Errorf("FetchObject = %v, %v", obj, err)
			}
		}()
	}
	wg.Wait()
	if n := hits.Load(); n != 1 {
		t.Errorf("server saw %d requests, want 1", n)
	}
}

func TestFetchObject_WaiterSurvivesLeaderCancellation(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		time.Sleep(100 * time.Millisecond)
		w.Write([]byte(`{"id":"y","type":"Note"}`))
	}))
	defer srv.Close()

	leaderCtx, cancel := context.WithCancel(context.Background())
	leaderDone := make(chan struct{})
	go func() {
		defer close(leaderDone)
		FetchObject(leaderCtx, srv.URL+"/obj")
	}()
	time.Sleep(30 * time.Millisecond) // let the leader start its request

	waiterDone := make(chan error, 1)
	go func() {
		_, err := FetchObject(context.Background(), srv.URL+"/obj")
		waiterDone <- err
	}()
	time.Sleep(30 * time.Millisecond)
	cancel()
	<-leaderDone

	if err := <-waiterDone; err != nil {
		t.Errorf("waiter should fetch for itself after the leader is cancelled; got %v", err)
	}
}

func TestFetchObject_RejectsOversizedBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"id":"big","content":"`))
		w.Write([]byte(strings.Repeat("a", maxObjectBytes)))
		w.Write([]byte(`"}`))
	}))
	defer srv.Close()

	if _, err := FetchObject(context.Background(), srv.URL+"/big"); err == nil {
		t.Error("expected an error for a body over the size cap")
	}
}
