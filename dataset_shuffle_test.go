package main

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"testing"
)

func TestShufflePreservesRepeatedObservationsAcrossDiskBatches(t *testing.T) {
	run := func(seed string) []int {
		var order []int
		e := (&Client{}).shuffleDatasetOrder(seed, func(emit func(dsSample) error) error {
			for i := range 2300 {
				if e := emit(dsSample{ID: fmt.Sprint(i % 8), Paths: []string{"x"}, Meta: json.RawMessage(strconv.Itoa(i))}); e != nil {
					return e
				}
			}
			return nil
		}, func(s dsSample) error {
			n, err := strconv.Atoi(string(s.Meta))
			if err != nil {
				return err
			}
			order = append(order, n)
			return nil
		})
		if e != nil {
			t.Fatal(e)
		}
		return order
	}
	a, b, c := run("1"), run("1"), run("2")
	if !slices.Equal(a, b) || slices.Equal(a, c) {
		t.Fatal("order seed mismatch")
	}
	slices.Sort(a)
	if len(a) != 2300 {
		t.Fatal("lost records")
	}
	for i, v := range a {
		if i != v {
			t.Fatal("duplicate observation", i, v)
		}
	}
}
