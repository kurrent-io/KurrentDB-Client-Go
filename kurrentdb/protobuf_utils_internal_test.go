package kurrentdb

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kurrent-io/KurrentDB-Client-Go/protos/kurrentdb/protocols/v1/persistent"
	api "github.com/kurrent-io/KurrentDB-Client-Go/protos/kurrentdb/protocols/v1/streams"
)

func TestUnparsableCreatedDateIsZeroTime(t *testing.T) {
	metadata := map[string]string{systemMetadataKeysCreated: "not-a-number"}

	require.True(t, createdFromProto(&api.ReadResp_ReadEvent_RecordedEvent{Metadata: metadata}).IsZero())
	require.True(t, createdFromPersistentProto(&persistent.ReadResp_ReadEvent_RecordedEvent{Metadata: metadata}).IsZero())
}
