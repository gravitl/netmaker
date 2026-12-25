package logger

import (
	"sync"
	"testing"
)

// Run with -race: Log reads the level while another goroutine sets it.
func TestSetVerbosityDuringLog(t *testing.T) {
	previous := Verbosity
	t.Cleanup(func() { SetVerbosity(previous) })
	for name, levels := range map[string][]int{"same": {1, 1}, "changed": {1, 2}} {
		t.Run(name, func(t *testing.T) {
			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range 1000 {
					SetVerbosity(levels[i%len(levels)])
				}
			}()
			for range 1000 {
				Log(3, "filtered")
			}
			wg.Wait()
			if want := levels[1]; Verbosity != want {
				t.Errorf("Verbosity = %d, want %d", Verbosity, want)
			}
		})
	}
}
