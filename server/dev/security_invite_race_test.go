// SPDX-License-Identifier: MPL-2.0

package dev

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"shaper/server/core"
	"shaper/server/web/handler"

	"github.com/labstack/echo/v5"
)

func performClaimInviteRequest(app *core.App, code, name, password string) (int, string, error) {
	body, _ := json.Marshal(map[string]string{
		"name":     name,
		"password": password,
	})
	req := httptest.NewRequest(http.MethodPost, "/api/invites/"+code+"/claim", bytes.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	recorder := httptest.NewRecorder()
	ctx := echo.New().NewContext(req, recorder)
	ctx.SetPath("/api/invites/:code/claim")
	ctx.SetPathValues(echo.PathValues{{Name: "code", Value: code}})
	err := handler.ClaimInvite(app)(ctx)
	var resp struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(recorder.Body.Bytes(), &resp)
	return recorder.Code, resp.Token, err
}

func TestSecurityConcurrentInviteClaimCreatesSingleAccount(t *testing.T) {
	app, cleanup := setupTestApp(t)
	defer cleanup()

	ctx := context.Background()
	adminID, err := core.CreateAdminUser(app, ctx, "admin@example.test", "AdminPassword123!", "Admin")
	if err != nil {
		t.Fatalf("failed to create admin user: %v", err)
	}

	adminCtx := core.ContextWithActor(ctx, &core.Actor{Type: core.ActorUser, ID: adminID})
	invite, err := core.CreateInvite(app, adminCtx, "invited@example.test")
	if err != nil {
		t.Fatalf("failed to create invite: %v", err)
	}

	const requests = 12
	type claimResult struct {
		idx      int
		password string
		status   int
		token    string
	}

	start := make(chan struct{})
	results := make(chan claimResult, requests)
	var wg sync.WaitGroup

	for i := 0; i < requests; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			pw := fmt.Sprintf("InvitedPassword-%d-123!", i)
			<-start
			status, token, err := performClaimInviteRequest(app, invite.Code, fmt.Sprintf("User %d", i), pw)
			if err != nil {
				results <- claimResult{idx: i, password: pw, status: 0}
				return
			}
			results <- claimResult{idx: i, password: pw, status: status, token: token}
		}(i)
	}

	close(start)
	wg.Wait()
	close(results)

	succeeded := 0
	rejected := 0
	var winningPassword string
	var losingPassword string
	for res := range results {
		switch res.status {
		case http.StatusOK:
			succeeded++
			winningPassword = res.password
			if res.token == "" {
				t.Errorf("winning claim request %d returned empty session token", res.idx)
			}
		case http.StatusConflict, http.StatusBadRequest:
			rejected++
			if res.token != "" {
				t.Errorf("rejected claim request %d unexpectedly returned a session token", res.idx)
			}
			if losingPassword == "" {
				losingPassword = res.password
			}
		default:
			t.Errorf("unexpected status %d for request %d", res.status, res.idx)
		}
	}

	if succeeded != 1 {
		t.Fatalf("successful invite claim responses = %d, want 1", succeeded)
	}
	if rejected != requests-1 {
		t.Fatalf("rejected invite claim responses = %d, want %d", rejected, requests-1)
	}

	var storedUsers int
	if err := app.Sqlite.Get(&storedUsers, `SELECT COUNT(*) FROM users WHERE email = 'invited@example.test' AND deleted_at IS NULL`); err != nil {
		t.Fatal(err)
	}
	if storedUsers != 1 {
		t.Fatalf("stored active users for invited@example.test = %d, want 1", storedUsers)
	}

	var remainingInvites int
	if err := app.Sqlite.Get(&remainingInvites, `SELECT COUNT(*) FROM invites`); err != nil {
		t.Fatal(err)
	}
	if remainingInvites != 0 {
		t.Fatalf("remaining invites = %d, want 0", remainingInvites)
	}

	var invitedSessions int
	if err := app.Sqlite.Get(&invitedSessions, `
		SELECT COUNT(*) FROM sessions s
		JOIN users u ON s.user_id = u.id
		WHERE u.email = 'invited@example.test'
	`); err != nil {
		t.Fatal(err)
	}
	if invitedSessions != 1 {
		t.Fatalf("sessions created for invited user = %d, want 1", invitedSessions)
	}

	// Only the winning claim's password can log in
	if _, err := core.Login(app, ctx, "invited@example.test", winningPassword); err != nil {
		t.Fatalf("expected winning password to authenticate, got error: %v", err)
	}
	if _, err := core.Login(app, ctx, "invited@example.test", losingPassword); err == nil {
		t.Fatalf("expected losing password not to authenticate")
	}
}
