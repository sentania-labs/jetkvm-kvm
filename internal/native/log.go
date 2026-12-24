package native

import (
	"github.com/jetkvm/kvm/internal/logging"
	"github.com/rs/zerolog"
)

var nativeLogger = logging.GetSubsystemLogger("native")
var displayLogger = logging.GetSubsystemLogger("display")

// diagnosticsLogger logs at info level whatever the default level is. The
// native process has the level ERROR by default, so a line that has to be in
// the log of every start goes here.
var diagnosticsLogger = logging.GetSubsystemLogger("diagnostics")

type nativeLogMessage struct {
	Level    zerolog.Level
	Message  string
	File     string
	FuncName string
	Line     int
}
