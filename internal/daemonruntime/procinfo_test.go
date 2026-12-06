package daemonruntime

import (
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProcessCreateTimeMillis_CurrentProcess(t *testing.T) {
	created, err := ProcessCreateTimeMillis(os.Getpid())
	require.NoError(t, err)
	assert.Greater(t, created, time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli())
	assert.LessOrEqual(t, created, time.Now().Add(time.Minute).UnixMilli())

	_, err = ProcessCreateTimeMillis(0)
	assert.Error(t, err)
	_, err = ProcessCreateTimeMillis(-1)
	assert.Error(t, err)
}

func TestProcessNameAndPPID_CurrentProcess(t *testing.T) {
	name, ppid, err := ProcessNameAndPPID(os.Getpid())
	require.NoError(t, err)
	assert.NotEmpty(t, name)
	assert.Equal(t, os.Getppid(), ppid)

	_, _, err = ProcessNameAndPPID(0)
	assert.Error(t, err)
	_, _, err = ProcessNameAndPPID(-1)
	assert.Error(t, err)
}
