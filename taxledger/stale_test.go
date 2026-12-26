package main

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValidateStaleFlags(t *testing.T) {
	require.NoError(t, validateStaleFlags(false, false, "", "", "", "", true))
	require.NoError(t, validateStaleFlags(true, false, "", "", "", "", false))
	require.NoError(t, validateStaleFlags(false, false, "list", "", "why", "who", false))
	require.NoError(t, validateStaleFlags(false, false, "", "list", "", "", false))
	require.Error(t, validateStaleFlags(true, false, "", "", "", "", true))
	require.Error(t, validateStaleFlags(true, true, "", "", "", "", false))
	require.Error(t, validateStaleFlags(false, false, "list", "list", "why", "who", false))
	require.Error(t, validateStaleFlags(false, false, "list", "", " ", "who", false))
	require.Error(t, validateStaleFlags(false, false, "list", "", "why", "", false))
	require.Error(t, validateStaleFlags(false, false, "", "list", "why", "who", false))
}
