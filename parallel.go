package main

import (
	"context"
	"sync"
)

// A tree worker already owns one token. A file may borrow idle tokens, but
// never waits for a second one. A full command cannot deadlock on itself.
func (c *Client) lanes(parts int) (int, func()) {
	limit := min(parts, max(1, c.jobs), 16)
	if c.slots == nil {
		return limit, func() {}
	}
	n := 1
	for n < limit {
		select {
		case c.slots <- struct{}{}:
			n++
		default:
			limit = n
		}
	}
	return n, func() {
		for range n - 1 {
			<-c.slots
		}
	}
}

// A fixed ring bounds both live data and out-of-order results, even if the
// very first range stalls. Only the producer and consumer touch the file's
// sequential hash and durable prefix. No goroutine survives an error return.
func pump[T any](c *Client, parts int, prepare func(int, *T) error, transfer func(*Client, int, *T) error, commit func(int, *T) error) error {
	if parts == 0 {
		return nil
	}
	width, release := c.lanes(parts)
	defer release()
	ctx := c.fetchContext
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithCancel(ctx)
	worker := *c
	worker.fetchContext = ctx
	type slot struct {
		value T
		done  chan error
	}
	ring := make([]slot, width)
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()
	for j := 0; j < parts+width; j++ {
		s := &ring[j%width]
		if j >= width {
			if err := <-s.done; err != nil {
				return err
			}
			if commit != nil {
				if err := commit(j-width, &s.value); err != nil {
					return err
				}
			}
		}
		if j >= parts {
			continue
		}
		if prepare != nil {
			if err := prepare(j, &s.value); err != nil {
				return err
			}
		}
		if s.done == nil {
			s.done = make(chan error, 1)
		}
		wg.Go(func() { s.done <- transfer(&worker, j, &s.value) })
	}
	return nil
}
