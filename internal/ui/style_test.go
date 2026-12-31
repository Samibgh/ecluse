package ui

import (
	"math"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// palette reads the --name: #rrggbb; custom properties of the :root block.
func palette(t *testing.T) map[string]string {
	t.Helper()
	b, err := os.ReadFile("static/style.css")
	if err != nil {
		t.Fatal(err)
	}
	css := string(b)
	start := strings.Index(css, ":root")
	if start < 0 {
		t.Fatal("style.css has no :root block")
	}
	end := strings.Index(css[start:], "}")
	vars := map[string]string{}
	re := regexp.MustCompile(`(--[a-z-]+)\s*:\s*(#[0-9a-fA-F]{6})\s*;`)
	for _, m := range re.FindAllStringSubmatch(css[start:start+end], -1) {
		vars[m[1]] = m[2]
	}
	return vars
}

func luminance(hex string) float64 {
	ch := func(s string) float64 {
		v, _ := strconv.ParseUint(s, 16, 8)
		c := float64(v) / 255
		if c <= 0.03928 {
			return c / 12.92
		}
		return math.Pow((c+0.055)/1.055, 2.4)
	}
	return 0.2126*ch(hex[1:3]) + 0.7152*ch(hex[3:5]) + 0.0722*ch(hex[5:7])
}

func contrast(a, b string) float64 {
	la, lb := luminance(a), luminance(b)
	if la < lb {
		la, lb = lb, la
	}
	return (la + 0.05) / (lb + 0.05)
}

func TestStylePaletteMeetsWCAGAA(t *testing.T) {
	p := palette(t)
	check := func(fg, bg string, min float64) {
		t.Helper()
		f, okf := p[fg]
		b, okb := p[bg]
		if !okf || !okb {
			t.Errorf("missing custom property: %s or %s", fg, bg)
			return
		}
		if c := contrast(f, b); c < min {
			t.Errorf("%s on %s: contrast %.2f < %.1f", fg, bg, c, min)
		}
	}
	for _, pair := range [][2]string{
		{"--text", "--bg"}, {"--text", "--surface"}, {"--text", "--raised"},
		{"--muted", "--bg"}, {"--muted", "--surface"}, {"--muted", "--raised"},
		{"--accent", "--bg"}, {"--accent", "--surface"},
		{"--btn-text", "--btn"},
		{"--ok", "--ok-bg"}, {"--warn", "--warn-bg"}, {"--danger", "--danger-bg"}, {"--accent", "--info-bg"},
		{"--danger", "--surface"},
	} {
		check(pair[0], pair[1], 4.5)
	}
	for _, pair := range [][2]string{{"--focus", "--bg"}, {"--focus", "--surface"}, {"--btn", "--bg"}} {
		check(pair[0], pair[1], 3)
	}
}

func TestStyleHasNoExternalURLs(t *testing.T) {
	b, err := os.ReadFile("static/style.css")
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"url(", "@import"} {
		if strings.Contains(string(b), bad) {
			t.Errorf("style.css contains %q", bad)
		}
	}
}

func styleCSS(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("static/style.css")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Form controls need a 3:1 border (WCAG 1.4.11) on every background they sit on.
func TestStyleInputBorderMeetsNonTextContrast(t *testing.T) {
	p := palette(t)
	for _, bg := range []string{"--bg", "--surface", "--raised"} {
		f, okf := p["--input-border"]
		b, okb := p[bg]
		if !okf || !okb {
			t.Fatalf("missing --input-border or %s", bg)
		}
		if c := contrast(f, b); c < 3 {
			t.Errorf("--input-border on %s: %.2f < 3", bg, c)
		}
	}
	if !regexp.MustCompile(`(?s)input, select, textarea \{[^}]*border: 1px solid var\(--input-border\)`).MatchString(styleCSS(t)) {
		t.Error("form controls do not use --input-border")
	}
}

// max-width is ignored on table cells: the ellipsis must sit on a block inside the cell.
func TestStyleHistoryTargetEllipsizesInnerBlock(t *testing.T) {
	re := regexp.MustCompile(`(?s)td\.target code \{[^}]*display: block[^}]*max-width:[^}]*text-overflow: ellipsis`)
	if !re.MatchString(styleCSS(t)) {
		t.Error("td.target code is not a truncated block")
	}
}

// On narrow screens the editor grid must keep minmax(0, …) so a wide result scrolls in its card.
func TestStyleNarrowSplitKeepsMinmaxZero(t *testing.T) {
	css := styleCSS(t)
	i := strings.Index(css, "@media (max-width: 50rem)")
	if i < 0 {
		t.Fatal("no narrow-screen media query")
	}
	if !strings.Contains(css[i:], ".split { grid-template-columns: minmax(0, 1fr); }") {
		t.Error("narrow .split drops minmax(0, …)")
	}
}
