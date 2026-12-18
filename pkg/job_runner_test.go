package pkg

import (
	"strings"
	"sync"
	"testing"
)

// Run with -race: job goroutines append output while HTTP handlers read it
func TestJobOutputConcurrentAccess(t *testing.T) {
	const jobs = 8
	const lines = 200
	var wg sync.WaitGroup
	for id := 1; id <= jobs; id++ {
		startJobOutput(id)
		wg.Add(2)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < lines; i++ {
				appendJobOutput(id, "line")
			}
		}(id)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < lines; i++ {
				getJobOutput(id)
			}
		}(id)
	}
	wg.Wait()
	for id := 1; id <= jobs; id++ {
		output, ok := getJobOutput(id)
		if !ok {
			t.Fatalf("job %d output missing", id)
		}
		if got := len(strings.Split(output, "\n")); got != lines {
			t.Errorf("job %d has %d lines, want %d", id, got, lines)
		}
		removeJobOutput(id)
		if _, ok := getJobOutput(id); ok {
			t.Errorf("job %d output should be gone after removal", id)
		}
	}
}
