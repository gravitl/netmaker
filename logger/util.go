package logger

import (
	"strings"
)

// Verbosity - current logging verbosity level (optionally set)
// use SetVerbosity to change it once Log may be running in other goroutines
var Verbosity = 0

// SetVerbosity - sets the verbosity level used by Log, safe for concurrent use with Log
func SetVerbosity(level int) {
	mu.Lock()
	defer mu.Unlock()
	Verbosity = level
}

// MakeString - makes a string using golang string builder
func MakeString(delimeter string, message ...string) string {
	var builder strings.Builder
	for i := range message {
		builder.WriteString(message[i])
		if delimeter != "" && i != len(message)-1 {
			builder.WriteString(delimeter)
		}
	}
	return builder.String()
}

func getVerbose() int32 {
	if Verbosity >= 1 && Verbosity <= 4 {
		return int32(Verbosity)
	}
	return int32(Verbosity)
}
