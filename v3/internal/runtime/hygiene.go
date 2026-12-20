package runtime

import (
	"bufio"
	"bytes"
	"df3/internal/book"
	"df3/internal/fault"
	"fmt"
	"io"
	"regexp"
	"strings"
)

var (
	cgnatPattern    = regexp.MustCompile(`\b100\.(?:6[4-9]|[7-9]\d|1[01]\d|12[0-7])\.\d{1,3}\.\d{1,3}\b`)
	magicDNSPattern = regexp.MustCompile(`(?i)\b[a-z0-9-]+\.[a-z0-9-]+\.ts\.net\b`)
)

func IsBundlePath(path string) bool {
	return strings.HasSuffix(strings.ToLower(strings.TrimSpace(path)), ".bundle")
}

// HygieneLine returns only finding kinds, never the matching text.
func HygieneLine(line string) []string {
	var kinds []string
	if book.Sensitive(line) {
		kinds = append(kinds, "sensitive")
	}
	if RetiredModel(line) {
		kinds = append(kinds, "retired_model")
	}
	if cgnatPattern.MatchString(line) {
		kinds = append(kinds, "cgnat")
	}
	if magicDNSPattern.MatchString(line) {
		kinds = append(kinds, "magicdns")
	}
	return kinds
}

// ScanHygieneContent shares the CLI's binary probe and line numbering with
// bounded draft snapshots. A file-level finding uses line zero.
func ScanHygieneContent(src io.Reader, report func(line int, kind string) error) error {
	const probeSize = 8192
	r := bufio.NewReaderSize(src, probeSize)
	probe, err := r.Peek(probeSize)
	if err != nil && err != io.EOF {
		return err
	}
	if bytes.IndexByte(probe, 0) >= 0 {
		return report(0, "binary")
	}
	scan := bufio.NewScanner(r)
	scan.Buffer(make([]byte, 64<<10), 16<<20)
	for n := 1; scan.Scan(); n++ {
		for _, kind := range HygieneLine(scan.Text()) {
			if err := report(n, kind); err != nil {
				return err
			}
		}
	}
	return scan.Err()
}

// CheckDraftHygiene inspects the exact bytes used for the manifest, without
// reopening any paths or applying repository baseline exceptions.
func CheckDraftHygiene(code, rel string, data []byte) error {
	fail := func(line int, kind string) error {
		if kind == "sensitive" {
			kind = "private"
		}
		label := fault.Summary(rel, 256)
		if label == "" || len(HygieneLine(label)) != 0 {
			label = "draft"
		}
		return fault.New(code, fmt.Sprintf("%s:%d:%s", label, line, kind))
	}
	if IsBundlePath(rel) {
		return fail(0, "bundle")
	}
	return ScanHygieneContent(bytes.NewReader(data), fail)
}
