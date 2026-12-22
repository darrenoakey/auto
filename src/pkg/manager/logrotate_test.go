package manager

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// runWriter feeds input through RunLogWriter at maxBytes and returns basePath.
func runWriter(t *testing.T, dir string, prefill []byte, input []byte, maxBytes int64) string {
	t.Helper()
	base := filepath.Join(dir, "svc_2026-01-02.log")
	if prefill != nil {
		if err := os.WriteFile(base, prefill, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := RunLogWriter(bytes.NewReader(input), base, maxBytes); err != nil {
		t.Fatalf("RunLogWriter: %v", err)
	}
	return base
}

// segmentZips lists published segment archives for base in name order.
func segmentZips(t *testing.T, base string) []string {
	t.Helper()
	stem := strings.TrimSuffix(base, ".log")
	matches, err := filepath.Glob(stem + ".*.log.zip")
	if err != nil {
		t.Fatal(err)
	}
	return matches
}

// segmentContents returns decompressed segment payloads in name order plus the
// live base content, proving total bytes and ordering across rollovers.
func segmentContents(t *testing.T, base string) (segments [][]byte, live []byte) {
	t.Helper()
	for _, zipPath := range segmentZips(t, base) {
		segment := strings.TrimSuffix(zipPath, ".zip")
		if _, err := os.Stat(segment); !os.IsNotExist(err) {
			t.Fatalf("closed segment %s should be removed after compression, stat err=%v", segment, err)
		}
		reader, err := zip.OpenReader(zipPath)
		if err != nil {
			t.Fatalf("open segment zip %s: %v", zipPath, err)
		}
		if len(reader.File) != 1 {
			t.Fatalf("segment zip %s holds %d entries, want 1", zipPath, len(reader.File))
		}
		rc, err := reader.File[0].Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(rc)
		_ = rc.Close()
		_ = reader.Close()
		if err != nil {
			t.Fatal(err)
		}
		segments = append(segments, data)
	}
	live, err := os.ReadFile(base)
	if err != nil {
		t.Fatal(err)
	}
	return segments, live
}

func joined(segments [][]byte, live []byte) []byte {
	var out []byte
	for _, s := range segments {
		out = append(out, s...)
	}
	return append(out, live...)
}

func TestDefaultLogRotateMaxBytesIsOneDecimalGigabyte(t *testing.T) {
	if DefaultLogRotateMaxBytes != 1_000_000_000 {
		t.Fatalf("DefaultLogRotateMaxBytes = %d, want 1000000000", DefaultLogRotateMaxBytes)
	}
	m := newTestManager(t)
	if got := m.logRotateMaxBytes(); got != DefaultLogRotateMaxBytes {
		t.Fatalf("default manager threshold = %d, want %d", got, DefaultLogRotateMaxBytes)
	}
	if MaxLogCompressions <= 0 || MaxLogCompressions > 4 {
		t.Fatalf("MaxLogCompressions = %d, want a small bound", MaxLogCompressions)
	}
}

func TestLogWriterBoundaries(t *testing.T) {
	cases := []struct {
		name         string
		input        int
		wantSegments int
		wantLive     int
	}{
		{"just before threshold", 99, 0, 99},
		{"exactly threshold", 100, 1, 0},
		{"one past threshold", 101, 1, 1},
		{"multiple rollovers", 350, 3, 50},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			input := bytes.Repeat([]byte("x"), tc.input)
			base := runWriter(t, dir, nil, input, 100)
			segments, live := segmentContents(t, base)
			if len(segments) != tc.wantSegments {
				t.Fatalf("segments = %d, want %d", len(segments), tc.wantSegments)
			}
			for i, s := range segments {
				if len(s) != 100 {
					t.Fatalf("segment %d holds %d bytes, want exactly 100", i, len(s))
				}
			}
			if len(live) != tc.wantLive {
				t.Fatalf("live segment holds %d bytes, want %d", len(live), tc.wantLive)
			}
			if got := joined(segments, live); !bytes.Equal(got, input) {
				t.Fatalf("reassembled %d bytes differ from written input", len(got))
			}
		})
	}
}

func TestLogWriterAdoptsOversizedPreexistingLogWhole(t *testing.T) {
	dir := t.TempDir()
	prefill := bytes.Repeat([]byte("o"), 250)
	base := runWriter(t, dir, prefill, []byte("new\n"), 100)
	segments, live := segmentContents(t, base)
	if len(segments) != 1 || len(segments[0]) != 250 {
		t.Fatalf("oversized pre-existing log segments = %v, want one whole 250-byte segment", segmentSizes(segments))
	}
	if string(live) != "new\n" {
		t.Fatalf("live after adoption = %q, want new output only", live)
	}
	if got := joined(segments, live); !bytes.Equal(got, append(prefill, []byte("new\n")...)) {
		t.Fatal("adoption lost or reordered bytes")
	}
}

func segmentSizes(segments [][]byte) []int {
	sizes := make([]int, len(segments))
	for i, s := range segments {
		sizes[i] = len(s)
	}
	return sizes
}

func TestLogWriterRecoversStaleTempAndLeftoverSegment(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "svc_2026-01-02.log")
	segment := filepath.Join(dir, "svc_2026-01-02.20000101T000000.000000000Z-1.log")
	if err := os.WriteFile(segment, []byte("recovered\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	stale := segment + ".zip.12345.tmp"
	if err := os.WriteFile(stale, []byte("partial"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := RunLogWriter(strings.NewReader("fresh\n"), base, 1000); err != nil {
		t.Fatalf("RunLogWriter: %v", err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale zip temp should be removed, stat err=%v", err)
	}
	segments, live := segmentContents(t, base)
	if len(segments) != 1 || string(segments[0]) != "recovered\n" {
		t.Fatalf("recovered segments = %q, want the leftover segment compressed", segments)
	}
	if string(live) != "fresh\n" {
		t.Fatalf("live = %q, want fresh output", live)
	}
}

func TestLogWriterCompressionFailureKeepsRawSegment(t *testing.T) {
	original := compressClosedSegment
	compressClosedSegment = func(string) error { return fmt.Errorf("simulated compression failure") }
	t.Cleanup(func() { compressClosedSegment = original })
	dir := t.TempDir()
	base := runWriter(t, dir, nil, bytes.Repeat([]byte("y"), 150), 100)
	segments := closedSegmentPaths(base)
	if len(segments) != 1 {
		t.Fatalf("raw segments after failed compression = %v, want 1 retained", segments)
	}
	raw, err := os.ReadFile(segments[0])
	if err != nil || len(raw) != 100 {
		t.Fatalf("retained raw segment = %d bytes err=%v, want 100 bytes intact", len(raw), err)
	}
	if info, err := os.Stat(base); err != nil || info.Size() != 50 {
		t.Fatalf("live segment after failed compression: info=%v err=%v, want 50 bytes", info, err)
	}
}

func TestValidateLogZipRejectsCorruptArchive(t *testing.T) {
	dir := t.TempDir()
	zipPath := filepath.Join(dir, "x.log.zip")
	if err := os.WriteFile(zipPath, []byte("not a zip"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := validateLogZip(zipPath, "x.log", 3); err == nil {
		t.Fatal("validateLogZip accepted a corrupt archive")
	}
}

func TestSpawnRotatesLiveServiceLog(t *testing.T) {
	m := newTestManager(t)
	m.logRotateMaxBytesOverride = 200
	// Emit numbered 20-byte-ish lines past several thresholds, interleaving
	// stdout and stderr, then stay alive so rotation provably happens while
	// the service is still running.
	command := "/bin/sh -c 'i=0; while [ $i -lt 40 ]; do echo line-$i-abcdefghij; echo err-$i-abcdefghij 1>&2; i=$((i+1)); done; sleep 30'"
	mustAdd(t, m, "noisy", command, nil)
	pid, err := m.StartProcess("noisy")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() { _ = m.StopProcess("noisy", true) })
	logPath := m.loadStateFile().Processes["noisy"].LogPath
	deadline := time.Now().Add(15 * time.Second)
	for {
		zips := segmentZips(t, logPath)
		if len(zips) >= 2 {
			break
		}
		if time.Now().After(deadline) {
			var found []string
			_ = filepath.Walk(filepath.Dir(logPath), func(p string, info os.FileInfo, err error) error {
				if err == nil && !info.IsDir() {
					found = append(found, fmt.Sprintf("%s(%d)", p, info.Size()))
				}
				return nil
			})
			content, _ := os.ReadFile(logPath)
			t.Fatalf("timed out waiting for live rollover; zips=%v pid=%d files=%v content=%q", zips, pid, found, content)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if _, alive := m.processStatus("noisy"); !alive {
		t.Fatal("service died during log rollover")
	}
	segments, live := segmentContents(t, logPath)
	if len(segments) < 2 {
		t.Fatalf("compressed segments = %d, want >= 2", len(segments))
	}
	for i, s := range segments {
		if int64(len(s)) > m.logRotateMaxBytes() {
			t.Fatalf("segment %d = %d bytes exceeds threshold %d", i, len(s), m.logRotateMaxBytes())
		}
	}
	all := string(joined(segments, live))
	if !strings.Contains(all, "line-0-") || !strings.Contains(all, "err-39-") {
		t.Fatalf("rotated log lost records; reassembled %d bytes", len(all))
	}
	if err := m.StopProcess("noisy", true); err != nil {
		t.Fatalf("stop after rollover: %v", err)
	}
}
