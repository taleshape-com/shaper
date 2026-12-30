// SPDX-License-Identifier: MPL-2.0

package dev

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"shaper/server/core"
	"shaper/server/web/handler"

	"github.com/golang-jwt/jwt/v5"
	"github.com/labstack/echo/v5"
)

func performDeleteUserRequest(app *core.App, actorUserID, targetUserID string) (int, error) {
	req := httptest.NewRequest(http.MethodDelete, "/api/users/"+targetUserID, nil)
	actor := &core.Actor{Type: core.ActorUser, ID: actorUserID}
	req = req.WithContext(core.ContextWithActor(req.Context(), actor))

	recorder := httptest.NewRecorder()
	ctx := echo.New().NewContext(req, recorder)
	ctx.SetPath("/api/users/:id")
	ctx.SetPathValues(echo.PathValues{{Name: "id", Value: targetUserID}})
	ctx.Set("user", jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"userId": actorUserID,
	}))

	err := handler.DeleteUser(app)(ctx)
	return recorder.Code, err
}

func TestSecurityConcurrentDeletionsPreserveLastUser(t *testing.T) {
	for _, totalUsers := range []int{2, 5} {
		t.Run(fmt.Sprintf("%d_users", totalUsers), func(t *testing.T) {
			app, cleanup := setupTestApp(t)
			defer cleanup()

			ctx := context.Background()
			type seededUser struct {
				id       string
				email    string
				password string
				token    string
			}

			users := make([]seededUser, 0, totalUsers)
			adminPass := "AdminPassword-0-123!"
			adminID, err := core.CreateAdminUser(app, ctx, "user0@example.test", adminPass, "User 0")
			if err != nil {
				t.Fatalf("failed to create admin user: %v", err)
			}
			adminTok, err := core.CreateSessionForUser(app, ctx, adminID)
			if err != nil {
				t.Fatalf("failed to create admin session: %v", err)
			}
			users = append(users, seededUser{
				id:       adminID,
				email:    "user0@example.test",
				password: adminPass,
				token:    adminTok,
			})

			adminCtx := core.ContextWithActor(ctx, &core.Actor{Type: core.ActorUser, ID: adminID})
			for i := 1; i < totalUsers; i++ {
				email := fmt.Sprintf("user%d@example.test", i)
				pw := fmt.Sprintf("UserPassword-%d-123!", i)
				inv, err := core.CreateInvite(app, adminCtx, email)
				if err != nil {
					t.Fatalf("failed to create invite for %s: %v", email, err)
				}
				uid, err := core.ClaimInvite(app, ctx, inv.Code, fmt.Sprintf("User %d", i), pw)
				if err != nil {
					t.Fatalf("failed to claim invite for %s: %v", email, err)
				}
				tok, err := core.CreateSessionForUser(app, ctx, uid)
				if err != nil {
					t.Fatalf("failed to create session for %s: %v", email, err)
				}
				users = append(users, seededUser{
					id:       uid,
					email:    email,
					password: pw,
					token:    tok,
				})
			}

			// Create a pending invite owned by each user so we can verify the survivor's invite stays intact
			inviteByUser := make(map[string]string, totalUsers)
			for i, u := range users {
				uCtx := core.ContextWithActor(ctx, &core.Actor{Type: core.ActorUser, ID: u.id})
				inv, err := core.CreateInvite(app, uCtx, fmt.Sprintf("pending-%d@example.test", i))
				if err != nil {
					t.Fatalf("failed to create pending invite for %s: %v", u.email, err)
				}
				inviteByUser[u.id] = inv.Code
			}

			// Synchronize concurrent mutual cross-deletes targeting every active user at once
			start := make(chan struct{})
			results := make(chan int, totalUsers)
			var wg sync.WaitGroup

			for i := 0; i < totalUsers; i++ {
				wg.Add(1)
				actor := users[(i+1)%totalUsers]
				target := users[i]
				go func(actorID, targetID string) {
					defer wg.Done()
					<-start
					status, err := performDeleteUserRequest(app, actorID, targetID)
					if err != nil {
						results <- 0
						return
					}
					results <- status
				}(actor.id, target.id)
			}

			close(start)
			wg.Wait()
			close(results)

			succeeded := 0
			conflicted := 0
			for status := range results {
				switch status {
				case http.StatusOK:
					succeeded++
				case http.StatusConflict:
					conflicted++
				default:
					t.Errorf("unexpected status %d", status)
				}
			}

			if succeeded != totalUsers-1 {
				t.Fatalf("successful deletions = %d, want %d", succeeded, totalUsers-1)
			}
			if conflicted != 1 {
				t.Fatalf("conflicted deletions = %d, want 1", conflicted)
			}

			var remainingIDs []string
			if err := app.Sqlite.Select(&remainingIDs, `SELECT id FROM users WHERE deleted_at IS NULL`); err != nil {
				t.Fatal(err)
			}
			if len(remainingIDs) != 1 {
				t.Fatalf("remaining active users = %d (%v), want 1", len(remainingIDs), remainingIDs)
			}

			// Find the surviving user and verify its existing session, pending invite, AND login still work
			var survivor seededUser
			for _, u := range users {
				if u.id == remainingIDs[0] {
					survivor = u
					break
				}
			}
			info, err := core.ValidToken(app, ctx, survivor.token)
			if err != nil || !info.Valid || info.UserID != survivor.id {
				t.Fatalf("expected surviving user's session to remain valid, got info=%+v err=%v", info, err)
			}
			if _, err := core.GetInvite(app, ctx, inviteByUser[survivor.id]); err != nil {
				t.Fatalf("expected surviving user's pending invite to remain intact, got err=%v", err)
			}
			if _, err := core.Login(app, ctx, survivor.email, survivor.password); err != nil {
				t.Fatalf("expected surviving user %s to still be able to log in, got err=%v", survivor.email, err)
			}

			// Unauthenticated first-user setup must remain disabled (409 Conflict)
			setupStatus, err := performSetupRequest(app, "attacker@example.test")
			if err != nil || setupStatus != http.StatusConflict {
				t.Fatalf("expected setup to remain blocked (409), got status=%d err=%v", setupStatus, err)
			}
		})
	}
}
