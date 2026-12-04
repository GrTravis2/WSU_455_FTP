package common

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

func TestRecords(t *testing.T) {
	for _, tc := range []struct {
		name     string
		payloads []string
		markers  []byte
		wire     string
	}{
		{"EOR", []string{"one"}, []byte{RecordEOR}, "one\xff\x01"},
		{"empty file", []string{""}, []byte{RecordEOF}, "\xff\x02"},
		{"empty record", []string{""}, []byte{RecordEOR | RecordEOF}, "\xff\x03"},
		{"last record", []string{"one"}, []byte{RecordEOR | RecordEOF}, "one\xff\x03"},
		{"separate EOF", []string{"one", ""}, []byte{RecordEOR, RecordEOF}, "one\xff\x01\xff\x02"},
		{"multiple and empty", []string{"", "one", "", "two", ""}, []byte{RecordEOR, RecordEOR, RecordEOR, RecordEOR, RecordEOR | RecordEOF}, "\xff\x01one\xff\x01\xff\x01two\xff\x01\xff\x03"},
		{"payload control bytes", []string{"\x00\x01\x02\x03\xff\r\n\n\r"}, []byte{RecordEOR | RecordEOF}, "\x00\x01\x02\x03\xff\xff\r\n\n\r\xff\x03"},
		{"large record", []string{strings.Repeat("a\xff", 4097)}, []byte{RecordEOR | RecordEOF}, strings.Repeat("a\xff\xff", 4097) + "\xff\x03"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var wire bytes.Buffer
			for i, payload := range tc.payloads {
				if err := EncodeRecord(&wire, iotest.DataErrReader(strings.NewReader(payload)), tc.markers[i]); err != nil {
					t.Fatal(err)
				}
			}
			if wire.String() != tc.wire {
				t.Fatalf("wire differs: got %d bytes, expected %d", wire.Len(), len(tc.wire))
			}
			// Split every escape/marker across reads and preserve following bytes.
			reader := bufio.NewReader(iotest.OneByteReader(strings.NewReader(wire.String() + "next")))
			for i, want := range tc.payloads {
				var payload bytes.Buffer
				marker, err := DecodeRecord(&payload, reader)
				if err != nil || marker != tc.markers[i] || payload.String() != want {
					t.Fatalf("record %d: marker %d, error %v, payload matches=%v", i, marker, err, payload.String() == want)
				}
			}
			remaining, err := io.ReadAll(reader)
			if err != nil || string(remaining) != "next" {
				t.Fatalf("read past marker: %q, %v", remaining, err)
			}
		})
	}
}

func TestRecordErrors(t *testing.T) {
	for _, tc := range []struct {
		wire string
		err  error
	}{
		{"", io.ErrUnexpectedEOF},
		{"payload", io.ErrUnexpectedEOF},
		{"payload\xff", io.ErrUnexpectedEOF},
		{"\xff\xff", io.ErrUnexpectedEOF},
		{"one\xff\x01", io.ErrUnexpectedEOF},  // EOR alone does not finish a file.
		{"payload\xff\x02", ErrInvalidRecord}, // Final EOR is mandatory.
		{"\xff\x00", ErrInvalidRecord},
		{"\xff\x04", ErrInvalidRecord},
	} {
		t.Run(tc.wire, func(t *testing.T) {
			reader := bufio.NewReader(iotest.OneByteReader(strings.NewReader(tc.wire)))
			var err error
			for err == nil {
				var marker byte
				marker, err = DecodeRecord(io.Discard, reader)
				if err == nil && marker&RecordEOF != 0 {
					t.Fatal("accepted malformed file")
				}
			}
			if !errors.Is(err, tc.err) {
				t.Fatalf("got %v, expected %v", err, tc.err)
			}
		})
	}
	for _, marker := range []byte{0, RecordEOF, 4, 0xff} {
		var wire bytes.Buffer
		if err := EncodeRecord(&wire, strings.NewReader("data"), marker); !errors.Is(err, ErrInvalidRecord) || wire.Len() != 0 {
			t.Fatalf("marker %d: error %v, wrote %d bytes", marker, err, wire.Len())
		}
	}
}

type recordFailWriter struct{ short bool }

func (w recordFailWriter) Write(b []byte) (int, error) {
	if w.short {
		return len(b) - 1, nil
	}
	return 0, io.ErrClosedPipe
}

func TestRecordIOErrors(t *testing.T) {
	if err := EncodeRecord(io.Discard, iotest.ErrReader(io.ErrClosedPipe), RecordEOR); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("encoding read error: %v", err)
	}
	if _, err := DecodeRecord(io.Discard, bufio.NewReader(iotest.ErrReader(io.ErrClosedPipe))); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("decoding read error: %v", err)
	}
	for _, tc := range []struct {
		writer io.Writer
		err    error
	}{
		{recordFailWriter{}, io.ErrClosedPipe},
		{recordFailWriter{short: true}, io.ErrShortWrite},
	} {
		for _, payload := range []string{"small", strings.Repeat("a", 8193)} {
			if err := EncodeRecord(tc.writer, strings.NewReader(payload), RecordEOR); !errors.Is(err, tc.err) {
				t.Errorf("encoding write error: %v, expected %v", err, tc.err)
			}
			if _, err := DecodeRecord(tc.writer, bufio.NewReader(strings.NewReader(payload+"\xff\x01"))); !errors.Is(err, tc.err) {
				t.Errorf("decoding write error: %v, expected %v", err, tc.err)
			}
		}
	}
}
