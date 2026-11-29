package main

import (
	"flag"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCorrectionCLIPreviewAndApply(t *testing.T) {
	args := []string{"--account-id", "3", "--from", "2026-01-01T00:00:00Z", "--through", "2026-01-02T00:00:00Z"}
	options, err := parseCorrectionOptions(args, io.Discard)
	require.NoError(t, err)
	require.False(t, options.Apply)
	options, err = parseCorrectionOptions(append(args, "--apply"), io.Discard)
	require.NoError(t, err)
	require.True(t, options.Apply)
	_, err = parseCorrectionOptions([]string{"--help"}, io.Discard)
	require.ErrorIs(t, err, flag.ErrHelp)
}

func TestCorrectionCLIRejectsInvalidArgumentsBeforeDatabase(t *testing.T) {
	base := []string{"--account-id=3", "--from=2026-01-01T00:00:00Z", "--through=2026-01-02T00:00:00Z"}
	for _, extra := range []string{"--account-id=0", "--account-id=-1", "--from=bad", "--from=0000-01-01T00:00:00Z", "--through=bad", "--through=2026-01-01T00:00:00Z", "--through=2025-01-01T00:00:00Z", "--apply=yes", "--unknown", "apply", "--evidence=does-not-exist.json"} {
		t.Run(extra, func(t *testing.T) {
			_, err := parseCorrectionOptions(append(append([]string{}, base...), extra), io.Discard)
			require.Error(t, err)
		})
	}
	_, err := parseCorrectionOptions(nil, io.Discard)
	require.Error(t, err)
}

func TestCorrectionCLIStrictEvidenceJSON(t *testing.T) {
	path := filepath.Join(t.TempDir(), "evidence.json")
	args := []string{"--account-id=3", "--from=2026-01-01T00:00:00Z", "--through=2026-01-02T00:00:00Z", "--evidence=" + path}
	for _, body := range []string{"null", "{}", "[null]", "[] {}", "[] trailing", `[{"source":"a","Source":"b"}]`, `[{"source":"a","command":{"OpenAIConsumption":{},"AccountID":3,"AccountID":4}}]`, `[{"source":"a","unknown":true}]`} {
		t.Run(body, func(t *testing.T) {
			require.NoError(t, os.WriteFile(path, []byte(body), 0600))
			_, err := parseCorrectionOptions(args, io.Discard)
			require.Error(t, err)
		})
	}
	require.NoError(t, os.WriteFile(path, []byte("[]\n"), 0600))
	options, err := parseCorrectionOptions(args, io.Discard)
	require.NoError(t, err)
	require.Empty(t, options.Evidence)
	file, err := os.OpenFile(path, os.O_WRONLY, 0600)
	require.NoError(t, err)
	require.NoError(t, file.Truncate((64<<20)+1))
	require.NoError(t, file.Close())
	_, err = parseCorrectionOptions(args, io.Discard)
	require.ErrorContains(t, err, "64 MiB")
}
