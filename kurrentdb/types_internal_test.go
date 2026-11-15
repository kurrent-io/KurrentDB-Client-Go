package kurrentdb

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStreamMetadataAclWithSeveralRolesRoundTrips(t *testing.T) {
	acl := Acl{}
	acl.AddReadRoles("$admins", "ops")

	written := StreamMetadata{}
	written.SetAcl(acl)

	props, err := written.toMap()
	require.NoError(t, err)

	data, err := json.Marshal(props)
	require.NoError(t, err)

	var decoded map[string]interface{}
	require.NoError(t, json.Unmarshal(data, &decoded))

	read, err := streamMetadataFromMap(decoded)
	require.NoError(t, err)

	readAcl, ok := read.Acl().(Acl)
	require.True(t, ok)
	require.Equal(t, []string{"$admins", "ops"}, readAcl.ReadRoles())
}
