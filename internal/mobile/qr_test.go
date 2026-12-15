package mobile

import (
	"strings"
	"testing"
)

func TestQRMatrixErrors(t *testing.T) {
	t.Parallel()

	if _, err := EncodeQRMatrix(""); err == nil {
		t.Fatal("expected error for empty content")
	}
	if _, err := EncodeQRMatrix(strings.Repeat("a", qrMaxBytes+1)); err == nil {
		t.Fatal("expected error for content exceeding Version 10-M capacity")
	}

	matrix, err := EncodeQRMatrix(strings.Repeat("a", qrMaxBytes))
	if err != nil {
		t.Fatalf("unexpected error at max capacity: %v", err)
	}
	if got, want := len(matrix), 17+4*10; got != want {
		t.Fatalf("max-capacity matrix size = %d, want %d", got, want)
	}

	if _, err := EncodeQRSVG(""); err == nil {
		t.Fatal("expected EncodeQRSVG error for empty content")
	}
	if _, err := EncodeQRSVG(strings.Repeat("a", qrMaxBytes+1)); err == nil {
		t.Fatal("expected EncodeQRSVG error for oversized content")
	}
}

func TestQRMatrixVersionsAndDimensions(t *testing.T) {
	t.Parallel()

	tailscaleURL := "https://macbook.tail1234.ts.net/#pair=abcdefghijklmnopqrstuv"
	if got := len(tailscaleURL); got != 60 {
		t.Fatalf("test URL length = %d, want 60", got)
	}
	v7URL := "https://example.com/" + strings.Repeat("x", 102)
	if got := len(v7URL); got != 122 {
		t.Fatalf("V7 test URL length = %d, want 122", got)
	}

	cases := []struct {
		name        string
		content     string
		wantVersion int
	}{
		{name: "V1", content: "https://a.co", wantVersion: 1},
		{name: "V4-tailscale-pairing-url", content: tailscaleURL, wantVersion: 4},
		{name: "V7-url", content: v7URL, wantVersion: 7},
		{name: "V8-url", content: v7URL + "y", wantVersion: 8},
		{name: "V10-max", content: strings.Repeat("a", qrMaxBytes), wantVersion: 10},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			matrix, err := EncodeQRMatrix(tc.content)
			if err != nil {
				t.Fatalf("EncodeQRMatrix(%d bytes): %v", len(tc.content), err)
			}
			wantSize := 17 + 4*tc.wantVersion
			if len(matrix) != wantSize {
				t.Fatalf("matrix size = %d, want %d (version %d)", len(matrix), wantSize, tc.wantVersion)
			}
			for r, row := range matrix {
				if len(row) != wantSize {
					t.Fatalf("row %d length = %d, want %d", r, len(row), wantSize)
				}
			}
		})
	}
}

func TestQRMatrixPatterns(t *testing.T) {
	t.Parallel()

	contents := []string{
		"https://a.co",
		"https://macbook.tail1234.ts.net/#pair=abcdefghijklmnopqrstuv",
		"https://example.com/" + strings.Repeat("x", 102),
		strings.Repeat("a", qrMaxBytes),
	}

	for _, content := range contents {
		content := content
		t.Run("len_"+itoa(len(content)), func(t *testing.T) {
			t.Parallel()

			matrix, err := EncodeQRMatrix(content)
			if err != nil {
				t.Fatalf("EncodeQRMatrix: %v", err)
			}
			size := len(matrix)

			// Finder patterns at top-left, top-right, and bottom-left.
			checkFinder(t, matrix, 0, 0)
			checkFinder(t, matrix, 0, size-7)
			checkFinder(t, matrix, size-7, 0)

			// Separators between finders and the rest of the symbol.
			for i := 0; i < 8; i++ {
				assertLight(t, matrix, 7, i, "top-left horizontal separator")
				assertLight(t, matrix, i, 7, "top-left vertical separator")
				assertLight(t, matrix, 7, size-1-i, "top-right horizontal separator")
				assertLight(t, matrix, i, size-8, "top-right vertical separator")
				assertLight(t, matrix, size-8, i, "bottom-left horizontal separator")
				if i < 7 {
					assertLight(t, matrix, size-7+i, 7, "bottom-left vertical separator")
				}
			}

			// Timing patterns (for versions 1..6 the alignment patterns do not
			// overwrite the timing lines).
			if version := (size - 17) / 4; version <= 6 {
				for i := 8; i < size-8; i++ {
					want := i%2 == 0
					if matrix[6][i] != want {
						t.Fatalf("horizontal timing at (6,%d) = %v, want %v", i, matrix[6][i], want)
					}
					if matrix[i][6] != want {
						t.Fatalf("vertical timing at (%d,6) = %v, want %v", i, matrix[i][6], want)
					}
				}
			}

			// Fixed dark module.
			if !matrix[size-8][8] {
				t.Fatalf("dark module at (%d,8) is light", size-8)
			}
		})
	}
}

func TestQRSVG(t *testing.T) {
	t.Parallel()

	content := "https://a.co"
	matrix, err := EncodeQRMatrix(content)
	if err != nil {
		t.Fatalf("EncodeQRMatrix: %v", err)
	}
	size := len(matrix)
	width := size + 2*qrQuietZone

	svg, err := EncodeQRSVG(content)
	if err != nil {
		t.Fatalf("EncodeQRSVG: %v", err)
	}

	prefix := `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 ` +
		itoa(width) + ` ` + itoa(width) +
		`" shape-rendering="crispEdges" role="img" aria-label="Pairing QR code">` +
		`<rect width="` + itoa(width) + `" height="` + itoa(width) + `" fill="#ffffff"/>` +
		`<path fill="#111113" d="M4,4h1v1h-1z`
	if !strings.HasPrefix(svg, prefix) {
		t.Fatalf("SVG prefix mismatch:\ngot  %q\nwant prefix %q", svg, prefix)
	}
	if !strings.HasSuffix(svg, `"/></svg>`) {
		t.Fatalf("SVG suffix mismatch: %q", svg)
	}
	if strings.ContainsAny(svg, "\r\n") {
		t.Fatal("SVG should be compact with no line breaks")
	}

	darkCount := 0
	for _, row := range matrix {
		for _, dark := range row {
			if dark {
				darkCount++
			}
		}
	}
	if got := strings.Count(svg, "M"); got != darkCount {
		t.Fatalf("SVG path commands = %d, want %d dark modules", got, darkCount)
	}
	if strings.Contains(svg, "M0,") || strings.Contains(svg, ",0h") {
		t.Fatal("SVG path should include the 4-module quiet zone offset")
	}

	// A larger version should scale the viewBox and quiet zone accordingly.
	svg2, err := EncodeQRSVG(strings.Repeat("a", qrMaxBytes))
	if err != nil {
		t.Fatalf("EncodeQRSVG(max): %v", err)
	}
	wantWidth := 17 + 4*10 + 2*qrQuietZone
	if !strings.Contains(svg2, `viewBox="0 0 `+itoa(wantWidth)+` `+itoa(wantWidth)+`"`) {
		t.Fatalf("SVG viewBox missing expected width %d", wantWidth)
	}
}

func TestQRFormatAndVersionBits(t *testing.T) {
	t.Parallel()

	if got, want := qrFormatBits(0), 0x5412; got != want {
		t.Fatalf("format bits for M/mask0 = %#x, want %#x", got, want)
	}
	wantVersions := map[int]int{
		7:  0x07C94,
		8:  0x085BC,
		9:  0x09A99,
		10: 0x0A4D3,
	}
	for version, want := range wantVersions {
		if got := qrVersionBits(version); got != want {
			t.Fatalf("version bits for V%d = %#x, want %#x", version, got, want)
		}
	}
}

func checkFinder(t *testing.T, matrix [][]bool, top, left int) {
	t.Helper()
	for dr := 0; dr < 7; dr++ {
		for dc := 0; dc < 7; dc++ {
			want := dr == 0 || dr == 6 || dc == 0 || dc == 6 ||
				(dr >= 2 && dr <= 4 && dc >= 2 && dc <= 4)
			if got := matrix[top+dr][left+dc]; got != want {
				t.Fatalf("finder module (%d,%d) = %v, want %v", top+dr, left+dc, got, want)
			}
		}
	}
}

func assertLight(t *testing.T, matrix [][]bool, row, col int, label string) {
	t.Helper()
	if matrix[row][col] {
		t.Fatalf("%s at (%d,%d) is dark, want light", label, row, col)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
