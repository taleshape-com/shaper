// SPDX-License-Identifier: MPL-2.0

package dev

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFindLegacySyntaxApps(t *testing.T) {
	local := map[string]LocalApp{
		"d-legacy": {
			ID:      "d-legacy",
			Name:    "Sales",
			Type:    "dashboard",
			Path:    "/metrics/",
			Content: "-- shaperid:d-legacy\n\nSELECT 'Sales'::SECTION;\nSELECT x::XAXIS, y::BARCHART FROM t;",
		},
		"t-legacy": {
			ID:      "t-legacy",
			Name:    "Hourly",
			Type:    "task",
			Path:    "/",
			Content: "-- shaperid:t-legacy\n\nSELECT INTERVAL '1h'::SCHEDULE;\nSELECT 1;",
		},
		"d-clean": {
			ID:      "d-clean",
			Name:    "Clean",
			Type:    "dashboard",
			Path:    "/",
			Content: "-- shaperid:d-clean\n-- Old comment: SELECT x::BARCHART\nSELECT 'Clean' AS \"#section\";\nSELECT x AS \"#xaxis\", y AS \"#barchart\" FROM t;",
		},
		"t-clean": {
			ID:      "t-clean",
			Name:    "CleanTask",
			Type:    "task",
			Path:    "/",
			Content: "-- shaperid:t-clean\n\nSELECT INTERVAL '1h' AS \"#schedule\";\nSELECT 1;",
		},
	}

	legacy := findLegacySyntaxApps(local)
	require.Len(t, legacy, 2)
	assert.Equal(t, "/Hourly.task.sql", formatLocalAppPath(legacy[0]))
	assert.Equal(t, "/metrics/Sales.dashboard.sql", formatLocalAppPath(legacy[1]))
}

func TestValidateResponseWarningsUnmarshal(t *testing.T) {
	raw := `{"valid":true,"duration":12,"warnings":["Deprecated SQL type-tag syntax detected."]}`
	var resp ValidateResponse
	require.NoError(t, json.Unmarshal([]byte(raw), &resp))
	assert.True(t, resp.Valid)
	assert.Equal(t, int64(12), resp.Duration)
	assert.Equal(t, []string{"Deprecated SQL type-tag syntax detected."}, resp.Warnings)
}
