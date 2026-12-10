package main

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

type readModelFailWriter struct{ calls int }

func (w *readModelFailWriter) Write([]byte) (int, error) {
	w.calls++
	return 0, errors.New("characterization write failure")
}

func TestReadModelCharacterization_OutputAndFailureOrder(t *testing.T) {
	for _, name := range []CommandName{CommandRoutes, CommandInventory, CommandInspect, CommandDoctor} {
		t.Run(string(name), func(t *testing.T) {
			opts := CommandOptions{Name: name, ConfigPath: filepath.Join("..", "..", "config", "config.yaml"), InstanceID: "openai-responses"}
			var out, stderr bytes.Buffer
			opts.Output = &out
			opts.ErrorOut = &stderr
			wantCode := 0
			if name == CommandDoctor {
				wantCode = 1
			}
			if code := RunCommand(context.Background(), opts); code != wantCode || stderr.Len() != 0 || !strings.HasPrefix(out.String(), "{\n  \"") || !strings.HasSuffix(out.String(), "\n") {
				t.Fatalf("code=%d out=%q stderr=%q", code, out.String(), stderr.String())
			}
			writer := &readModelFailWriter{}
			opts.Output = writer
			stderr.Reset()
			if code := RunCommand(context.Background(), opts); code != 1 || writer.calls != 1 || stderr.String() != string(name)+": encode: characterization write failure\n" {
				t.Fatalf("code=%d calls=%d stderr=%q", code, writer.calls, stderr.String())
			}
			opts.ConfigPath = filepath.Join(t.TempDir(), "missing.yaml")
			writer.calls = 0
			stderr.Reset()
			if code := RunCommand(context.Background(), opts); code != 1 || writer.calls != 0 || !strings.HasPrefix(stderr.String(), "bootstrap failed: ") {
				t.Fatalf("code=%d calls=%d stderr=%q", code, writer.calls, stderr.String())
			}
		})
	}
	writer := &readModelFailWriter{}
	var stderr bytes.Buffer
	opts := CommandOptions{Name: CommandDoctor, ConfigPath: filepath.Join(t.TempDir(), "missing.yaml"), InstanceID: "  ", Output: writer, ErrorOut: &stderr}
	if code := RunCommand(context.Background(), opts); code != 2 || writer.calls != 0 || stderr.String() != "aipstd doctor: --instance <configured-backend-id> is required\n" {
		t.Fatalf("code=%d stderr=%q", code, stderr.String())
	}
	opts.ConfigPath = filepath.Join("..", "..", "config", "config.yaml")
	opts.InstanceID = "unknown-instance"
	stderr.Reset()
	if code := RunCommand(context.Background(), opts); code != 1 || writer.calls != 1 || stderr.String() != "doctor: encode: characterization write failure\n" {
		t.Fatalf("code=%d calls=%d stderr=%q", code, writer.calls, stderr.String())
	}
}
