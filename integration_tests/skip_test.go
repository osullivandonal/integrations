package contract // change to match the package line in integration_test.go

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A skip marks a known, accepted failure. Skips live in skips/<package>.txt,
// one per line:
//
//	<text that appears in the failure message>  # <why it is expected>
type skip struct {
	match, reason string
	used          bool
}

// loadSkips reads skips/<pkg>.txt. A package with no file has no skips.
func loadSkips(t *testing.T, pkg string) []*skip {
	t.Helper()
	f, err := os.Open(filepath.Join("skips", pkg+".txt"))
	if err != nil {
		return nil
	}
	defer f.Close()

	var out []*skip
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		match, reason, _ := strings.Cut(line, "#")
		out = append(out, &skip{match: strings.TrimSpace(match), reason: strings.TrimSpace(reason)})
	}
	return out
}

// fail reports a failure unless a skip covers it, in which case it is logged
// (visible with -v) and the test carries on.
func fail(t *testing.T, skips []*skip, format string, args ...any) {
	t.Helper()
	msg := fmt.Sprintf(format, args...)
	for _, s := range skips {
		if strings.Contains(msg, s.match) {
			s.used = true
			first, _, _ := strings.Cut(msg, "\n")
			t.Logf("EXPECTED (%s): %s", s.reason, first)
			return
		}
	}
	t.Error(msg)
}

// checkStale fails for skips that matched nothing, so the list cannot rot:
// once a panel starts passing, its skip has to be removed.
func checkStale(t *testing.T, pkg string, skips []*skip) {
	t.Helper()
	for _, s := range skips {
		if !s.used {
			t.Errorf("skips/%s.txt: %q matched no failure; remove it", pkg, s.match)
		}
	}
}
