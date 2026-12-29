// SPDX-License-Identifier: MPL-2.0

package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"shaper/server/core"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetSystemConfig_NATSDeprecatedFlag(t *testing.T) {
	cases := []struct {
		name           string
		backend        core.StateBackend
		wantDeprecated bool
	}{
		{"default_empty_is_nats", "", true},
		{"explicit_nats", core.StateBackendNATS, true},
		{"direct_sqlite", core.StateBackendSQLite, false},
		{"postgres", core.StateBackendPostgres, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			app := &core.App{StateBackend: tc.backend}
			e := echo.New()
			req := httptest.NewRequest(http.MethodGet, "/api/system/config", nil)
			rec := httptest.NewRecorder()
			c := e.NewContext(req, rec)

			require.NoError(t, GetSystemConfig(app)(c))
			require.Equal(t, http.StatusOK, rec.Code)

			var body map[string]any
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
			assert.Equal(t, tc.wantDeprecated, body["natsDeprecated"])
		})
	}
}
