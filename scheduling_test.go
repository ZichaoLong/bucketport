package main

import (
	"context"
	"sync"
	"testing"
	"time"
)

func waitQueued(t *testing.T, p *fairPool, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		p.mu.Lock()
		v := len(p.waiting)
		p.mu.Unlock()
		if v == n {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("scheduler queue did not reach", n)
}
func TestFairHostAdmission(t *testing.T) {
	data := newPool(4, 8, 32)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var held []func()
	for u := range 4 {
		for j := range 8 {
			release, e := data.acquire(ctx, owner{uint32(u), int32(1 + j/4)})
			if e != nil {
				t.Fatal(e)
			}
			held = append(held, release)
		}
	}
	queued := make(chan uint32, 16)
	var wg sync.WaitGroup
	for _, id := range []owner{{0, 1}, {0, 3}, {4, 1}, {5, 1}} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			release, e := data.acquire(ctx, id)
			if e == nil {
				queued <- id.uid
				<-ctx.Done()
				release()
			}
		}()
	}
	waitQueued(t, data, 4)
	// The full data pool is unrelated to a laptop's site authorization.
	control := newPool(16, 16, 128)
	release, e := control.acquire(ctx, owner{0, 99})
	if e != nil {
		t.Fatal(e)
	}
	release()
	for i := range 2 {
		held[i]()
		held[i] = nil
	}
	a, b := <-queued, <-queued
	if a+b != 9 || a == b {
		t.Fatal("new UIDs did not share released capacity", a, b)
	}
	cancel()
	wg.Wait()
	for _, r := range held {
		if r != nil {
			r()
		}
	}
	if data.active != 0 || len(data.waiting) != 0 {
		t.Fatal("leaked permits")
	}
}
func TestAdmissionCommandAndUID(t *testing.T) {
	p := newPool(4, 8, 32)
	ctx := context.Background()
	var held []func()
	for j := range 8 {
		r, _ := p.acquire(ctx, owner{1, int32(j / 4)})
		held = append(held, r)
	}
	for _, id := range []owner{{1, 0}, {1, 4}} {
		c, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
		_, e := p.acquire(c, id)
		cancel()
		if e == nil {
			t.Fatal("limit missing", id)
		}
	}
	for _, r := range held {
		r()
	}
}

func TestProgressReusedAndRetryAccounting(t *testing.T) {
	p := &progress{activities: map[*activity]bool{}}
	p.discover(100)
	p.discover(60)
	a := p.start("resumed", 100)
	a.credited(30)
	first, second := &attemptProgress{a: a}, &attemptProgress{a: a}
	first.add(12)
	second.add(70)
	first.finish(false)
	first.add(30) // late bytes cannot affect another request
	second.finish(true)
	a.end(true, false)
	p.start("unchanged", 60).end(true, true)
	if p.accepted != 70 || p.reused != 90 || p.done != 2 || p.skipped != 1 || p.accepted+p.reused != p.bytes {
		t.Fatal("progress counted incorrect bytes", p.accepted, p.reused, p.bytes)
	}
}
