package kurrentdb

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestApplyLoggerPassesArgsThrough(t *testing.T) {
	var got []interface{}
	conf := Configuration{
		Logger: func(_ LogLevel, _ string, args ...interface{}) {
			got = args
		},
	}

	conf.applyLogger(LogWarn, "Unknown setting: %s", "foo")

	require.Equal(t, []interface{}{"foo"}, got)
}
