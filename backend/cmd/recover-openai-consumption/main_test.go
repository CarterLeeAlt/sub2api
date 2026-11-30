package main

import (
	"flag"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRecoveryCLIPreviewAndApply(t *testing.T) {
	args := []string{"--account-id=21", "--legacy-before=2026-01-01T00:00:00Z"}
	options, err := parseRecoveryOptions(args, io.Discard)
	require.NoError(t, err)
	require.False(t, options.Apply)
	_, err = parseRecoveryOptions(append(args, "--apply"), io.Discard)
	require.ErrorContains(t, err, "every relevant old instance")
	for _, extra := range [][]string{{"--apply", "--confirm-all-legacy-owners-stopped"}, {"--apply", "--evidence=verified record"}} {
		_, err = parseRecoveryOptions(append(append([]string{}, args...), extra...), io.Discard)
		require.Error(t, err)
	}
	options, err = parseRecoveryOptions(append(args, "--apply", "--confirm-all-legacy-owners-stopped", "--evidence=verified rollout record"), io.Discard)
	require.NoError(t, err)
	require.True(t, options.Apply)
	_, err = parseRecoveryOptions([]string{"--help"}, io.Discard)
	require.ErrorIs(t, err, flag.ErrHelp)
}

func TestRecoveryCLIRejectsUnsafeInputs(t *testing.T) {
	base := []string{"--account-id=21", "--legacy-before=2026-01-01T00:00:00Z"}
	for _, extra := range []string{"--account-id=0", "--account-id=-1", "--legacy-before=bad", "--legacy-before=0000-01-01T00:00:00Z", "--legacy-before=2999-01-01T00:00:00Z", "--apply=yes", "--unknown", "apply", "--apply", "--confirm-all-legacy-owners-stopped=true --apply"} {
		t.Run(extra, func(t *testing.T) {
			_, err := parseRecoveryOptions(append(append([]string{}, base...), extra), io.Discard)
			require.Error(t, err)
		})
	}
}
