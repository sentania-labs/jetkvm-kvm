package kvm

import (
	"encoding/json"
	"testing"

	"github.com/rs/zerolog"

	"github.com/jetkvm/kvm/internal/native"
)

// screenNative is a native process whose display shows one screen.
type screenNative struct {
	native.EmptyNativeInterface
	screen string
}

func (n *screenNative) UIGetCurrentScreen() string { return n.screen }

func TestGetDisplayScreenReturnsTheScreenOfTheDisplay(t *testing.T) {
	original := nativeInstance
	t.Cleanup(func() { nativeInstance = original })

	handler, ok := rpcHandlers["getDisplayScreen"]
	if !ok {
		t.Fatal("getDisplayScreen is not a method")
	}
	if len(handler.Params) != 0 || len(handler.OptionalParams) != 0 {
		t.Fatalf("getDisplayScreen takes %v %v, want nothing", handler.Params, handler.OptionalParams)
	}
	// It has the access of the other getters of the display.
	if got, want := handler.role(), rpcHandlers["getDisplayRotation"].role(); got != want {
		t.Fatalf("getDisplayScreen needs the role %v, getDisplayRotation %v", got, want)
	}

	// An empty name is a display that has not started.
	for _, screen := range []string{"home_screen", "console_screen", ""} {
		nativeInstance = &screenNative{screen: screen}
		result, err := callRPCHandler(zerolog.Nop(), handler, map[string]any{}, nil, nil)
		if err != nil {
			t.Fatalf("screen %q: %v", screen, err)
		}
		answer, err := json.Marshal(result)
		if err != nil {
			t.Fatal(err)
		}
		if want := `{"screen":"` + screen + `"}`; string(answer) != want {
			t.Errorf("the answer is %s, want %s", answer, want)
		}
	}
}
