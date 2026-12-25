// Package powerscreentest drives the power page of the built-in display on the
// machine that runs the tests: the screen code of the native library with the
// real LVGL and its touch reader. It needs the source of LVGL, which a native
// build fetches into ../cgo/build; JETKVM_LVGL_SRC names another copy of the
// same version. Without one the test is skipped.
package powerscreentest

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
)

var build = struct {
	once   sync.Once
	dir    string
	binary string
	skip   string
	err    error
}{}

func TestMain(m *testing.M) {
	code := m.Run()
	if build.dir != "" {
		_ = os.RemoveAll(build.dir)
	}
	os.Exit(code)
}

func command(dir, name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		return &buildError{cmd.String(), string(out), err}
	}
	return nil
}

type buildError struct {
	command, output string
	err             error
}

func (e *buildError) Error() string { return e.command + ": " + e.err.Error() + "\n" + e.output }

func buildHarness() {
	source := os.Getenv("JETKVM_LVGL_SRC")
	if source == "" {
		source = "../cgo/build/_deps/lvgl-src"
	}
	if _, err := os.Stat(filepath.Join(source, "lvgl.h")); err != nil {
		build.skip = "no LVGL source at " + source
		return
	}
	for _, tool := range []string{"gcc", "ar", "patch", "bash"} {
		if _, err := exec.LookPath(tool); err != nil {
			build.skip = "no " + tool
			return
		}
	}
	build.binary, build.err = compile(source)
}

func compile(source string) (string, error) {
	dir, err := os.MkdirTemp("", "powerscreen")
	if err != nil {
		return "", err
	}
	build.dir = dir
	cgo, err := filepath.Abs("../cgo")
	if err != nil {
		return "", err
	}

	// A copy, so that the patch of the native build can be put on a source
	// that does not have it.
	lvgl := filepath.Join(dir, "lvgl")
	if err := os.CopyFS(filepath.Join(lvgl, "src"), os.DirFS(filepath.Join(source, "src"))); err != nil {
		return "", err
	}
	headers, _ := filepath.Glob(filepath.Join(source, "*.h"))
	for _, header := range headers {
		data, err := os.ReadFile(header)
		if err != nil {
			return "", err
		}
		if err := os.WriteFile(filepath.Join(lvgl, filepath.Base(header)), data, 0o600); err != nil {
			return "", err
		}
	}
	driver, err := os.ReadFile(filepath.Join(lvgl, "src/drivers/evdev/lv_evdev.c"))
	if err != nil {
		return "", err
	}
	if !strings.Contains(string(driver), "lv_evdev_get_contact_changes") {
		if err := command(lvgl, "patch", "-p1", "-f", "-i", filepath.Join(cgo, "lvgl-evdev-contacts.patch")); err != nil {
			return "", err
		}
	}

	config, err := os.ReadFile(filepath.Join(cgo, "lvgl_defconfig"))
	if err != nil {
		return "", err
	}
	flags := []string{"-w", "-O1", "-D_GNU_SOURCE", "-include", "sys/types.h", "-DLV_CONF_SKIP", "-DLV_COLOR_DEPTH=16", "-DLV_MEM_SIZE=1048576",
		"-I" + dir, "-I" + lvgl}
	for _, match := range regexp.MustCompile(`(?m)^CONFIG_(LV_USE_\w+)=y$`).FindAllStringSubmatch(string(config), -1) {
		flags = append(flags, "-D"+match[1]+"=1")
	}

	var sources []string
	err = filepath.WalkDir(filepath.Join(lvgl, "src"), func(path string, entry fs.DirEntry, err error) error {
		if err == nil && strings.HasSuffix(path, ".c") {
			sources = append(sources, path)
		}
		return err
	})
	if err != nil {
		return "", err
	}
	objects := make([]string, len(sources))
	errs := make([]error, len(sources))
	var wg sync.WaitGroup
	slots := make(chan struct{}, runtime.NumCPU())
	for i, path := range sources {
		objects[i] = filepath.Join(dir, strconv.Itoa(i)+".o")
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			errs[i] = command(dir, "gcc", append(append([]string{}, flags...), "-c", path, "-o", objects[i])...)
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return "", err
		}
	}
	library := filepath.Join(dir, "liblvgl.a")
	if err := command(dir, "ar", append([]string{"rcs", library}, objects...)...); err != nil {
		return "", err
	}

	// The index of the screen's objects is made as the native build makes it.
	if err := os.Symlink(filepath.Join(cgo, "ui"), filepath.Join(dir, "ui")); err != nil {
		return "", err
	}
	if err := command(dir, "bash", filepath.Join(cgo, "ui_index.gen.sh")); err != nil {
		return "", err
	}

	flags = append(flags, "-I"+cgo, "-I"+filepath.Join(cgo, "ui"))
	screen := filepath.Join(dir, "screen.o")
	args := append(append([]string{}, flags...),
		"-Dlv_linux_fbdev_create=harness_display_create",
		"-Dlv_linux_fbdev_set_file=harness_set_file",
		"-Dlv_evdev_discovery_start=harness_discovery_start",
		"-c", filepath.Join(cgo, "screen.c"), "-o", screen)
	if err := command(dir, "gcc", args...); err != nil {
		return "", err
	}

	harness, err := filepath.Abs("testdata/harness.c")
	if err != nil {
		return "", err
	}
	ui := []string{harness, screen, filepath.Join(dir, "ui_index.c")}
	for _, pattern := range []string{"ui/*.c", "ui/fonts/*.c", "ui/images/*.c", "console_still.c", "power_hold.c", "log_handler.c"} {
		matches, _ := filepath.Glob(filepath.Join(cgo, pattern))
		ui = append(ui, matches...)
	}
	binary := filepath.Join(dir, "harness")
	args = append(append(append([]string{}, flags...), ui...), library, "-lm", "-lpthread", "-o", binary)
	return binary, command(dir, "gcc", args...)
}

// drive does one case and returns the lines that the harness printed, without
// the log lines of the screen code.
func drive(t *testing.T, name string) []string {
	t.Helper()
	build.once.Do(buildHarness)
	if build.skip != "" {
		t.Skip(build.skip)
	}
	if build.err != nil {
		t.Fatal(build.err)
	}
	pipe := filepath.Join(t.TempDir(), "touch")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(build.binary, pipe, name).Output()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	var lines []string
	for line := range strings.Lines(string(out)) {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "[") {
			lines = append(lines, line)
		}
	}
	return lines
}

// events drops the times.
func events(lines []string) string {
	var names []string
	for _, line := range lines {
		name, _, _ := strings.Cut(line, "@")
		names = append(names, name)
	}
	return strings.Join(names, ",")
}

func holdMs(t *testing.T) int {
	t.Helper()
	header, err := os.ReadFile("../cgo/power_hold.h")
	if err != nil {
		t.Fatal(err)
	}
	match := regexp.MustCompile(`#define POWER_HOLD_SECONDS (\d+)`).FindSubmatch(header)
	if match == nil {
		t.Fatal("no hold time")
	}
	seconds, _ := strconv.Atoi(string(match[1]))
	return seconds * 1000
}

func TestAFullHoldSendsOnce(t *testing.T) {
	for _, name := range []string{"full", "full-90"} {
		lines := drive(t, name)
		if got := events(lines); got != "press,dcPowerHold,dcPowerOff" {
			t.Fatalf("%s: %s", name, got)
		}
		at := func(i int) int {
			_, ms, _ := strings.Cut(lines[i], "@")
			n, _ := strconv.Atoi(ms)
			return n
		}
		if held := at(2) - at(0); held < holdMs(t) || held > holdMs(t)+200 {
			t.Fatalf("%s: sent after %d ms, want %d", name, held, holdMs(t))
		}
	}
}

func TestWhatDoesNotSend(t *testing.T) {
	for name, want := range map[string]string{
		"tap":                        "dcPowerHold",
		"slide-off":                  "dcPowerHold",
		"slide-off-and-back":         "dcPowerHold",
		"swipe":                      "dcPowerHold",
		"new-contact-in-one-read":    "dcPowerHold",
		"second-finger":              "dcPowerHold",
		"events-lost":                "dcPowerHold",
		"rotate-180":                 "dcPowerHold",
		"rotate-90":                  "dcPowerHold",
		"page-away-and-back":         "dcPowerHold",
		"text-away-and-back":         "dcPowerHold",
		"dim-and-lit":                "dcPowerHold",
		"press-while-dim":            "",
		"tap-during-message":         "message stays",
		"prompt":                     "prompt ok",
		"lift-and-press-in-one-read": "dcPowerHold,dcPowerHold,dcPowerOff",
	} {
		t.Run(name, func(t *testing.T) {
			if got := events(drive(t, name)); got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		})
	}
}
