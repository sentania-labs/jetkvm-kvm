package native

import (
	"bytes"
	"strings"
	"testing"

	"github.com/rs/zerolog"
)

func TestUIMemoryIsLoggedAtInfoAndLowMemoryAsAWarning(t *testing.T) {
	for name, tc := range map[string]struct {
		free, total uint32
		want        string
	}{
		"enough":         {free: 66428, total: 123648, want: `"level":"info","free":66428,"total":123648,"message":"lvgl memory after the screens"`},
		"low":            {free: 1024, total: 58244, want: `"level":"warn","free":1024,"total":58244,"message":"lvgl memory after the screens is low`},
		"not the device": {free: 0, total: 0, want: ""},
	} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			logger := zerolog.New(&out)
			logUIMemory(&logger, func() (uint32, uint32) { return tc.free, tc.total })
			if tc.want == "" {
				if out.Len() != 0 {
					t.Fatalf("logged %q, want nothing", out.String())
				}
				return
			}
			if !strings.Contains(out.String(), tc.want) {
				t.Fatalf("logged %q, want it to contain %q", out.String(), tc.want)
			}
		})
	}
}

// The line has to be in the log of a start with the default level, in the
// native process too, where the default is ERROR.
func TestUIMemoryLoggerLogsAtTheDefaultLevel(t *testing.T) {
	if level := diagnosticsLogger.GetLevel(); level > zerolog.InfoLevel {
		t.Fatalf("the logger of the memory line has the level %s, want info or lower", level)
	}
	if level := nativeLogger.GetLevel(); level <= zerolog.InfoLevel {
		t.Skipf("the native logger has the level %s here: the log level is set by the environment", level)
	}
}
