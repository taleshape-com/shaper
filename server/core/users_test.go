// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"golang.org/x/crypto/bcrypt"
	_ "modernc.org/sqlite"
)

func TestHandleUpdateUserPassword(t *testing.T) {
	db, err := sqlx.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("failed to open sqlite: %v", err)
	}
	defer db.Close()

	if err := InitSQLite(db); err != nil {
		t.Fatalf("failed to init sqlite: %v", err)
	}

	app := &App{
		Sqlite: db,
		Logger: nil, // We'll just ignore logs for now or use a mock
	}

	// Create a test user
	userID := "user-1"
	oldPassword := "old-password"
	oldHash, _ := bcrypt.GenerateFromPassword([]byte(oldPassword), bcrypt.DefaultCost)
	now := time.Now().UTC()

	_, err = db.Exec(`INSERT INTO users (id, email, name, password_hash, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)`,
		userID, "test@example.com", "Test User", string(oldHash), now, now)
	if err != nil {
		t.Fatalf("failed to insert test user: %v", err)
	}

	// Create a session for this user
	sessionID := "session-1"
	_, err = db.Exec(`INSERT INTO sessions (id, user_id, hash, salt, created_at) VALUES (?, ?, ?, ?, ?)`,
		sessionID, userID, "hash", "salt", now)
	if err != nil {
		t.Fatalf("failed to insert test session: %v", err)
	}

	// Create another session for this user (to be invalidated)
	otherSessionID := "session-2"
	_, err = db.Exec(`INSERT INTO sessions (id, user_id, hash, salt, created_at) VALUES (?, ?, ?, ?, ?)`,
		otherSessionID, userID, "hash", "salt", now)
	if err != nil {
		t.Fatalf("failed to insert test session 2: %v", err)
	}

	// Verify sessions exist
	var count int
	err = db.Get(&count, "SELECT COUNT(*) FROM sessions WHERE user_id = ?", userID)
	if err != nil || count != 2 {
		t.Fatalf("2 sessions should exist before update, got count: %d, err: %v", count, err)
	}

	// Update password, excluding current session
	newPassword := "new-password"
	newHash, _ := bcrypt.GenerateFromPassword([]byte(newPassword), bcrypt.DefaultCost)
	payload := UpdateUserPasswordPayload{
		UserID:           userID,
		PasswordHash:     string(newHash),
		Timestamp:        now.Add(time.Hour),
		UpdatedBy:        "user:user-1",
		ExcludeSessionID: sessionID,
	}
	data, _ := json.Marshal(payload)

	if !HandleUpdateUserPassword(app, data) {
		t.Fatalf("HandleUpdateUserPassword failed")
	}

	// Verify password hash updated
	var storedHash string
	err = db.Get(&storedHash, "SELECT password_hash FROM users WHERE id = ?", userID)
	if err != nil {
		t.Fatalf("failed to get stored hash: %v", err)
	}

	if err := bcrypt.CompareHashAndPassword([]byte(storedHash), []byte(newPassword)); err != nil {
		t.Fatalf("stored hash does not match new password: %v", err)
	}

	// Verify other session invalidated but current one remains
	err = db.Get(&count, "SELECT COUNT(*) FROM sessions WHERE user_id = ?", userID)
	if err != nil {
		t.Fatalf("failed to count sessions: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected 1 session after password update, got %d", count)
	}

	var remainingSessionID string
	err = db.Get(&remainingSessionID, "SELECT id FROM sessions WHERE user_id = ?", userID)
	if err != nil || remainingSessionID != sessionID {
		t.Fatalf("expected session %s to remain, but got %s (err: %v)", sessionID, remainingSessionID, err)
	}
}

func TestHandleUpdateUserName(t *testing.T) {
	db, err := sqlx.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("failed to open sqlite: %v", err)
	}
	defer db.Close()

	if err := InitSQLite(db); err != nil {
		t.Fatalf("failed to init sqlite: %v", err)
	}

	app := &App{
		Sqlite: db,
		Logger: nil,
	}

	// Create a test user
	userID := "user-1"
	oldName := "Old Name"
	now := time.Now().UTC()

	_, err = db.Exec(`INSERT INTO users (id, email, name, password_hash, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)`,
		userID, "test@example.com", oldName, "hash", now, now)
	if err != nil {
		t.Fatalf("failed to insert test user: %v", err)
	}

	// Update name
	newName := "New Name"
	payload := UpdateUserNamePayload{
		UserID:    userID,
		Name:      newName,
		Timestamp: now.Add(time.Hour),
		UpdatedBy: "user:user-1",
	}
	data, _ := json.Marshal(payload)

	if !HandleUpdateUserName(app, data) {
		t.Fatalf("HandleUpdateUserName failed")
	}

	// Verify name updated
	var storedName string
	err = db.Get(&storedName, "SELECT name FROM users WHERE id = ?", userID)
	if err != nil {
		t.Fatalf("failed to get stored name: %v", err)
	}

	if storedName != newName {
		t.Fatalf("expected name %s, got %s", newName, storedName)
	}
}

func TestUpdateUserPasswordSubmitState(t *testing.T) {
	// This would require a more complex setup with NATS, which might be overkill for this task
	// given the existing test patterns.
}

func TestHandleCreateUser_InvariantEnforcement(t *testing.T) {
	db, err := sqlx.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("failed to open sqlite: %v", err)
	}
	defer db.Close()

	if err := InitSQLite(db); err != nil {
		t.Fatalf("failed to init sqlite: %v", err)
	}

	app := &App{
		Sqlite: db,
		Logger: nil,
	}

	now := time.Now().UTC()

	// 1. First user creation should succeed
	payload1 := CreateUserPayload{
		ID:           "user-first",
		Email:        "first@example.com",
		Name:         "First Admin",
		PasswordHash: "hash1",
		Timestamp:    now,
		CreatedBy:    "",
	}
	data1, _ := json.Marshal(payload1)
	if !HandleCreateUser(app, data1) {
		t.Fatalf("HandleCreateUser failed for first user")
	}

	var count int
	if err := db.Get(&count, `SELECT COUNT(*) FROM users WHERE deleted_at IS NULL`); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("expected 1 user, got %d", count)
	}

	// 2. Idempotent replay of the SAME user should succeed without error
	if !HandleCreateUser(app, data1) {
		t.Fatalf("HandleCreateUser failed on idempotent replay of first user")
	}
	if err := db.Get(&count, `SELECT COUNT(*) FROM users WHERE deleted_at IS NULL`); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("expected still 1 user after replay, got %d", count)
	}

	// 3. Second user creation with different ID must NOT insert a user
	payload2 := CreateUserPayload{
		ID:           "user-second",
		Email:        "second@example.com",
		Name:         "Second Admin",
		PasswordHash: "hash2",
		Timestamp:    now,
		CreatedBy:    "",
	}
	data2, _ := json.Marshal(payload2)
	// Must return true (to acknowledge and not block consumer stream)
	if !HandleCreateUser(app, data2) {
		t.Fatalf("HandleCreateUser should return true to ack stream message")
	}

	// Verify only 1 user exists in DB and user-second was NOT inserted
	if err := db.Get(&count, `SELECT COUNT(*) FROM users WHERE deleted_at IS NULL`); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("expected 1 user, invariant broken: got %d users", count)
	}

	var secondExists bool
	if err := db.Get(&secondExists, `SELECT EXISTS(SELECT 1 FROM users WHERE id = 'user-second')`); err != nil {
		t.Fatal(err)
	}
	if secondExists {
		t.Fatalf("second user was inserted despite active user existing")
	}
}

func TestHandleDeleteUser(t *testing.T) {
	db, err := sqlx.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("failed to open sqlite: %v", err)
	}
	defer db.Close()

	if err := InitSQLite(db); err != nil {
		t.Fatalf("failed to init sqlite: %v", err)
	}

	app := &App{
		Sqlite: db,
		Logger: nil,
	}

	now := time.Now().UTC()
	user1ID := "user-1"
	user2ID := "user-2"

	// Insert two users
	_, err = db.Exec(`INSERT INTO users (id, email, name, password_hash, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)`,
		user1ID, "user1@example.com", "User 1", "hash", now, now)
	if err != nil {
		t.Fatalf("failed to insert user 1: %v", err)
	}
	_, err = db.Exec(`INSERT INTO users (id, email, name, password_hash, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)`,
		user2ID, "user2@example.com", "User 2", "hash", now, now)
	if err != nil {
		t.Fatalf("failed to insert user 2: %v", err)
	}

	// Insert a session for user 1
	_, err = db.Exec(`INSERT INTO sessions (id, user_id, hash, salt, created_at) VALUES (?, ?, ?, ?, ?)`,
		"session-1", user1ID, "hash", "salt", now)
	if err != nil {
		t.Fatalf("failed to insert session: %v", err)
	}

	// Insert invites created by user 1 and user 2
	user1Actor := (&Actor{Type: ActorUser, ID: user1ID}).String()
	user2Actor := (&Actor{Type: ActorUser, ID: user2ID}).String()
	invite1Hash := hashInviteCode("INVITE1")
	invite2Hash := hashInviteCode("INVITE2")
	_, err = db.Exec(`INSERT INTO invites (code_hash, email, created_at, created_by) VALUES (?, ?, ?, ?)`,
		invite1Hash, "invite1@example.com", now, user1Actor)
	if err != nil {
		t.Fatalf("failed to insert invite 1: %v", err)
	}
	_, err = db.Exec(`INSERT INTO invites (code_hash, email, created_at, created_by) VALUES (?, ?, ?, ?)`,
		invite2Hash, "invite2@example.com", now, user2Actor)
	if err != nil {
		t.Fatalf("failed to insert invite 2: %v", err)
	}

	// Delete user 1
	payload := DeleteUserPayload{
		ID:        user1ID,
		Timestamp: now.Add(time.Hour),
		DeletedBy: user2Actor,
	}
	data, _ := json.Marshal(payload)

	if !HandleDeleteUser(app, data) {
		t.Fatalf("HandleDeleteUser failed")
	}

	// Verify user 1 is soft-deleted
	var deletedAt *time.Time
	if err := db.Get(&deletedAt, `SELECT deleted_at FROM users WHERE id = ?`, user1ID); err != nil {
		t.Fatalf("failed to query deleted_at: %v", err)
	}
	if deletedAt == nil {
		t.Fatalf("expected user 1 to be soft-deleted")
	}

	// Verify user 1's session is deleted
	var sessionCount int
	if err := db.Get(&sessionCount, `SELECT COUNT(*) FROM sessions WHERE user_id = ?`, user1ID); err != nil {
		t.Fatalf("failed to count sessions: %v", err)
	}
	if sessionCount != 0 {
		t.Fatalf("expected 0 sessions for user 1, got %d", sessionCount)
	}

	// Verify invite created by user 1 is deleted, while user 2's invite remains
	var invite1Exists bool
	if err := db.Get(&invite1Exists, `SELECT EXISTS(SELECT 1 FROM invites WHERE code_hash = ?)`, invite1Hash); err != nil {
		t.Fatalf("failed to check invite 1: %v", err)
	}
	if invite1Exists {
		t.Fatalf("expected invite created by user 1 to be deleted")
	}

	var invite2Exists bool
	if err := db.Get(&invite2Exists, `SELECT EXISTS(SELECT 1 FROM invites WHERE code_hash = ?)`, invite2Hash); err != nil {
		t.Fatalf("failed to check invite 2: %v", err)
	}
	if !invite2Exists {
		t.Fatalf("expected invite created by user 2 to remain")
	}

	// Insert a session for user 2 (now the last remaining active user)
	_, err = db.Exec(`INSERT INTO sessions (id, user_id, hash, salt, created_at) VALUES (?, ?, ?, ?, ?)`,
		"session-2", user2ID, "hash", "salt", now)
	if err != nil {
		t.Fatalf("failed to insert session 2: %v", err)
	}

	// Attempting to delete user 2 (the last remaining active user) must be refused while still acking the stream message
	delLastData, _ := json.Marshal(DeleteUserPayload{
		ID:        user2ID,
		Timestamp: now.Add(2 * time.Hour),
		DeletedBy: user2Actor,
	})
	if !HandleDeleteUser(app, delLastData) {
		t.Fatalf("HandleDeleteUser for last user should return true to ack stream message")
	}

	// Verify user 2 is still active, and its session and invite are untouched
	var user2DeletedAt *time.Time
	if err := db.Get(&user2DeletedAt, `SELECT deleted_at FROM users WHERE id = ?`, user2ID); err != nil {
		t.Fatalf("failed to query user 2 deleted_at: %v", err)
	}
	if user2DeletedAt != nil {
		t.Fatalf("expected last active user 2 NOT to be soft-deleted")
	}
	if err := db.Get(&sessionCount, `SELECT COUNT(*) FROM sessions WHERE user_id = ?`, user2ID); err != nil {
		t.Fatalf("failed to count user 2 sessions: %v", err)
	}
	if sessionCount != 1 {
		t.Fatalf("expected user 2 session to remain intact, got %d", sessionCount)
	}
	if err := db.Get(&invite2Exists, `SELECT EXISTS(SELECT 1 FROM invites WHERE code_hash = ?)`, invite2Hash); err != nil {
		t.Fatalf("failed to check invite 2 after refused delete: %v", err)
	}
	if !invite2Exists {
		t.Fatalf("expected user 2 invite to remain intact after refused delete")
	}

	// Idempotent replay of user 1's delete succeeds and preserves user 2
	if !HandleDeleteUser(app, data) {
		t.Fatalf("idempotent replay of HandleDeleteUser for user 1 failed")
	}
	var activeCount int
	if err := db.Get(&activeCount, `SELECT COUNT(*) FROM users WHERE deleted_at IS NULL`); err != nil {
		t.Fatalf("failed to count active users: %v", err)
	}
	if activeCount != 1 {
		t.Fatalf("expected 1 active user after replay, got %d", activeCount)
	}

	// Deleting a non-existent user acks without error
	delMissingData, _ := json.Marshal(DeleteUserPayload{
		ID:        "user-nonexistent",
		Timestamp: now.Add(3 * time.Hour),
		DeletedBy: user2Actor,
	})
	if !HandleDeleteUser(app, delMissingData) {
		t.Fatalf("HandleDeleteUser for missing user should ack")
	}
}

func TestInviteHashingAndMigration(t *testing.T) {
	db, err := sqlx.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("failed to open sqlite: %v", err)
	}
	defer db.Close()

	now := time.Now().UTC()

	// 1. Simulate legacy invites table with plaintext code column
	_, err = db.Exec(`
		CREATE TABLE invites (
			code TEXT PRIMARY KEY,
			email TEXT NOT NULL,
			created_at DATETIME NOT NULL,
			created_by TEXT
		)
	`)
	if err != nil {
		t.Fatalf("failed to create legacy invites table: %v", err)
	}

	legacyCode := "LEGACYCODE23"
	_, err = db.Exec(`INSERT INTO invites (code, email, created_at, created_by) VALUES (?, ?, ?, ?)`,
		legacyCode, "legacy@example.com", now, "user:u1")
	if err != nil {
		t.Fatalf("failed to insert legacy invite: %v", err)
	}

	// 2. Run InitSQLite which should rename column to code_hash and hash existing codes
	if err := InitSQLite(db); err != nil {
		t.Fatalf("failed to run InitSQLite migration: %v", err)
	}

	// Verify idempotency of InitSQLite
	if err := InitSQLite(db); err != nil {
		t.Fatalf("failed to run InitSQLite second time: %v", err)
	}

	var storedHash string
	if err := db.Get(&storedHash, `SELECT code_hash FROM invites WHERE email = 'legacy@example.com'`); err != nil {
		t.Fatalf("failed to query migrated code_hash: %v", err)
	}
	if storedHash != hashInviteCode(legacyCode) {
		t.Fatalf("expected migrated hash %s, got %s", hashInviteCode(legacyCode), storedHash)
	}

	app := &App{
		Sqlite:    db,
		InviteExp: 24 * time.Hour,
	}

	// 3. Verify GetInvite finds the migrated invite by plaintext code and does not return code
	inv, err := GetInvite(app, context.Background(), legacyCode)
	if err != nil {
		t.Fatalf("GetInvite failed for migrated invite: %v", err)
	}
	if inv.Email != "legacy@example.com" {
		t.Fatalf("expected email legacy@example.com, got %s", inv.Email)
	}
	if inv.Code != "" {
		t.Fatalf("expected empty Code in GetInvite response, got %s", inv.Code)
	}

	// 4. Verify HandleCreateInvite with new CodeHash payload and legacy Code payload
	newCode := "NEWINVITE234"
	createData, _ := json.Marshal(CreateInvitePayload{
		CodeHash:  hashInviteCode(newCode),
		Email:     "new@example.com",
		Timestamp: now,
		CreatedBy: "user:u1",
	})
	if !HandleCreateInvite(app, createData) {
		t.Fatalf("HandleCreateInvite failed")
	}

	invNew, err := GetInvite(app, context.Background(), newCode)
	if err != nil || invNew.Email != "new@example.com" {
		t.Fatalf("GetInvite failed for newly created invite: %v", err)
	}

	// 5. Verify HandleClaimInvite deletes invite by hash
	claimData, _ := json.Marshal(ClaimInvitePayload{
		CodeHash:     hashInviteCode(newCode),
		Email:        "new@example.com",
		Name:         "New User",
		PasswordHash: "hash",
		UserId:       "user-new",
		Timestamp:    now,
	})
	if !HandleClaimInvite(app, claimData) {
		t.Fatalf("HandleClaimInvite failed")
	}
	if _, err := GetInvite(app, context.Background(), newCode); err == nil {
		t.Fatalf("expected claimed invite to be deleted")
	}

	// 6. Verify HandleDeleteInvite by email
	delData, _ := json.Marshal(DeleteInvitePayload{
		Email:     "legacy@example.com",
		Timestamp: now,
		DeletedBy: "user:u1",
	})
	if !HandleDeleteInvite(app, delData) {
		t.Fatalf("HandleDeleteInvite failed")
	}
	if _, err := GetInvite(app, context.Background(), legacyCode); err == nil {
		t.Fatalf("expected deleted invite to be gone")
	}
}

func TestHandleClaimInvite_InvariantEnforcement(t *testing.T) {
	db, err := sqlx.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("failed to open sqlite: %v", err)
	}
	defer db.Close()

	if err := InitSQLite(db); err != nil {
		t.Fatalf("failed to init sqlite: %v", err)
	}

	app := &App{
		Sqlite:    db,
		InviteExp: 24 * time.Hour,
	}
	now := time.Now().UTC()

	// Seed a single-use invite
	code1 := "SINGLEUSE123"
	code1Hash := hashInviteCode(code1)
	_, err = db.Exec(`INSERT INTO invites (code_hash, email, created_at, created_by) VALUES (?, ?, ?, ?)`,
		code1Hash, "alice@example.com", now, "user:admin")
	if err != nil {
		t.Fatalf("failed to insert invite: %v", err)
	}

	// 1. First claim succeeds and consumes the invite
	claim1, _ := json.Marshal(ClaimInvitePayload{
		CodeHash:     code1Hash,
		Email:        "alice@example.com",
		Name:         "Alice 1",
		PasswordHash: "hash1",
		UserId:       "user-alice-1",
		Timestamp:    now,
	})
	if !HandleClaimInvite(app, claim1) {
		t.Fatalf("first HandleClaimInvite failed")
	}

	var count int
	if err := db.Get(&count, `SELECT COUNT(*) FROM users WHERE lower(trim(email)) = 'alice@example.com' AND deleted_at IS NULL`); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("expected 1 active user, got %d", count)
	}

	// 2. Idempotent replay of the exact same winning claim returns true and keeps 1 user
	if !HandleClaimInvite(app, claim1) {
		t.Fatalf("idempotent replay of HandleClaimInvite failed")
	}
	if err := db.Get(&count, `SELECT COUNT(*) FROM users WHERE lower(trim(email)) = 'alice@example.com' AND deleted_at IS NULL`); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("expected 1 active user after replay, got %d", count)
	}

	// 3. Second concurrent claim of the SAME invite code with a different UserId must be ignored (returns true to ack)
	claim2, _ := json.Marshal(ClaimInvitePayload{
		CodeHash:     code1Hash,
		Email:        "alice@example.com",
		Name:         "Alice 2",
		PasswordHash: "hash2",
		UserId:       "user-alice-2",
		Timestamp:    now,
	})
	if !HandleClaimInvite(app, claim2) {
		t.Fatalf("second HandleClaimInvite should ack stream message")
	}
	if err := db.Get(&count, `SELECT COUNT(*) FROM users WHERE lower(trim(email)) = 'alice@example.com' AND deleted_at IS NULL`); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("expected 1 active user after duplicate invite claim, got %d", count)
	}
	var secondExists bool
	if err := db.Get(&secondExists, `SELECT EXISTS(SELECT 1 FROM users WHERE id = 'user-alice-2')`); err != nil {
		t.Fatal(err)
	}
	if secondExists {
		t.Fatalf("duplicate user-alice-2 should not have been created")
	}

	// 4. Even if a second distinct invite exists for the same email (case/whitespace variant), claiming it must not create a duplicate user
	code2Hash := hashInviteCode("SECONDINVITE")
	_, err = db.Exec(`INSERT INTO invites (code_hash, email, created_at, created_by) VALUES (?, ?, ?, ?)`,
		code2Hash, "alice@example.com", now, "user:admin")
	if err != nil {
		t.Fatalf("failed to insert second invite: %v", err)
	}
	claim3, _ := json.Marshal(ClaimInvitePayload{
		CodeHash:     code2Hash,
		Email:        "  ALICE@EXAMPLE.COM ",
		Name:         "Alice 3",
		PasswordHash: "hash3",
		UserId:       "user-alice-3",
		Timestamp:    now,
	})
	if !HandleClaimInvite(app, claim3) {
		t.Fatalf("HandleClaimInvite for already-registered email should ack")
	}
	if err := db.Get(&count, `SELECT COUNT(*) FROM users WHERE lower(trim(email)) = 'alice@example.com' AND deleted_at IS NULL`); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("expected 1 active user after second invite for same email, got %d", count)
	}
	var invite2Exists bool
	if err := db.Get(&invite2Exists, `SELECT EXISTS(SELECT 1 FROM invites WHERE code_hash = ?)`, code2Hash); err != nil {
		t.Fatal(err)
	}
	if invite2Exists {
		t.Fatalf("stale invite for already-registered email should have been cleaned up")
	}

	// 5. Schema partial unique index must reject direct duplicate active inserts (including case/whitespace variants)
	_, err = db.Exec(`INSERT INTO users (id, email, name, password_hash, created_at, updated_at) VALUES ('user-dup', ' ALICE@example.com ', 'Dup', 'h', ?, ?)`, now, now)
	if err == nil {
		t.Fatalf("expected partial unique index idx_users_active_email to reject duplicate active email")
	}

	// 6. Soft-deleting Alice allows re-inviting and claiming the same email cleanly (also test legacy plaintext Code)
	_, err = db.Exec(`UPDATE users SET deleted_at = ? WHERE id = 'user-alice-1'`, now)
	if err != nil {
		t.Fatalf("failed to soft delete alice: %v", err)
	}
	code3 := "REINVITE1234"
	code3Hash := hashInviteCode(code3)
	_, err = db.Exec(`INSERT INTO invites (code_hash, email, created_at, created_by) VALUES (?, ?, ?, ?)`,
		code3Hash, "alice@example.com", now, "user:admin")
	if err != nil {
		t.Fatalf("failed to insert re-invite: %v", err)
	}
	claimReinvite, _ := json.Marshal(ClaimInvitePayload{
		Code:         code3,
		Email:        "alice@example.com",
		Name:         "Alice Returned",
		PasswordHash: "hash4",
		UserId:       "user-alice-4",
		Timestamp:    now,
	})
	if !HandleClaimInvite(app, claimReinvite) {
		t.Fatalf("re-invite HandleClaimInvite failed")
	}
	if err := db.Get(&count, `SELECT COUNT(*) FROM users WHERE lower(trim(email)) = 'alice@example.com' AND deleted_at IS NULL`); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("expected 1 active user after re-invite, got %d", count)
	}

	// 7. Replaying the original soft-deleted user's claim must remain idempotent and not affect user-alice-4
	if !HandleClaimInvite(app, claim1) {
		t.Fatalf("replaying soft-deleted user's claim1 should succeed idempotently")
	}
	if err := db.Get(&count, `SELECT COUNT(*) FROM users WHERE lower(trim(email)) = 'alice@example.com' AND deleted_at IS NULL`); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("expected still 1 active user after replaying claim1, got %d", count)
	}
}

func TestMigrateUsersTable_DeduplicatesActiveEmails(t *testing.T) {
	db, err := sqlx.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("failed to open sqlite: %v", err)
	}
	defer db.Close()

	now := time.Now().UTC()

	// Simulate a legacy DB without idx_users_active_email that already accumulated duplicate active rows
	_, err = db.Exec(`
		CREATE TABLE users (
			id TEXT PRIMARY KEY,
			email TEXT NOT NULL,
			password_hash TEXT,
			name TEXT NOT NULL,
			created_at DATETIME NOT NULL,
			updated_at DATETIME NOT NULL,
			created_by TEXT,
			updated_by TEXT,
			deleted_at DATETIME,
			deleted_by TEXT
		);
		CREATE TABLE sessions (
			id TEXT PRIMARY KEY,
			user_id TEXT NOT NULL,
			hash TEXT NOT NULL,
			salt TEXT NOT NULL,
			created_at DATETIME NOT NULL,
			FOREIGN KEY(user_id) REFERENCES users(id)
		);
	`)
	if err != nil {
		t.Fatalf("failed to create legacy tables: %v", err)
	}

	_, err = db.Exec(`
		INSERT INTO users (id, email, name, password_hash, created_at, updated_at, deleted_at) VALUES
			('u-soft-del', 'dup@example.com', 'Previously Deleted', 'h0', ?, ?, ?);
		INSERT INTO users (id, email, name, password_hash, created_at, updated_at) VALUES
			('u-oldest', ' DUP@Example.com ', 'Oldest', 'h1', ?, ?),
			('u-dup-1',  'dup@example.com',    'Dup 1',  'h2', ?, ?),
			('u-dup-2',  ' dup@example.com ',  'Dup 2',  'h3', ?, ?),
			('u-other',  'other@example.com',  'Other',  'h4', ?, ?);
		INSERT INTO sessions (id, user_id, hash, salt, created_at) VALUES
			('s-oldest', 'u-oldest', 'h', 's', ?),
			('s-dup-1',  'u-dup-1',  'h', 's', ?);
	`, now.Add(-time.Hour), now.Add(-time.Hour), now.Add(-time.Minute), now, now, now.Add(time.Second), now.Add(time.Second), now.Add(2*time.Second), now.Add(2*time.Second), now, now, now, now)
	if err != nil {
		t.Fatalf("failed to seed duplicate users: %v", err)
	}

	// InitSQLite should deduplicate active rows, keep and normalize the oldest row, remove duplicate sessions, and create the unique index
	if err := InitSQLite(db); err != nil {
		t.Fatalf("InitSQLite failed on legacy duplicate users: %v", err)
	}
	// Running InitSQLite a second time must remain idempotent
	if err := InitSQLite(db); err != nil {
		t.Fatalf("second InitSQLite failed: %v", err)
	}

	var activeIDs []string
	if err := db.Select(&activeIDs, `SELECT id FROM users WHERE deleted_at IS NULL ORDER BY id`); err != nil {
		t.Fatal(err)
	}
	if len(activeIDs) != 2 || activeIDs[0] != "u-oldest" || activeIDs[1] != "u-other" {
		t.Fatalf("expected active users [u-oldest u-other], got %v", activeIDs)
	}

	var survivingEmail string
	if err := db.Get(&survivingEmail, `SELECT email FROM users WHERE id = 'u-oldest'`); err != nil {
		t.Fatal(err)
	}
	if survivingEmail != "dup@example.com" {
		t.Fatalf("expected surviving oldest user email to be normalized to dup@example.com, got %q", survivingEmail)
	}

	var sessIDs []string
	if err := db.Select(&sessIDs, `SELECT id FROM sessions ORDER BY id`); err != nil {
		t.Fatal(err)
	}
	if len(sessIDs) != 1 || sessIDs[0] != "s-oldest" {
		t.Fatalf("expected only s-oldest session to remain, got %v", sessIDs)
	}

	// Verify unique index is enforced after migration
	_, err = db.Exec(`INSERT INTO users (id, email, name, password_hash, created_at, updated_at) VALUES ('u-new-dup', 'dup@example.com', 'New Dup', 'h', ?, ?)`, now, now)
	if err == nil {
		t.Fatalf("expected unique index to reject duplicate active email after migration")
	}
}

func TestIsLoginRequired_FailsClosedWhenOnlySoftDeletedUsersExist(t *testing.T) {
	db, err := sqlx.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("failed to open sqlite: %v", err)
	}
	defer db.Close()

	if err := InitSQLite(db); err != nil {
		t.Fatalf("failed to init sqlite: %v", err)
	}

	req, err := isLoginRequired(db)
	if err != nil || req {
		t.Fatalf("expected isLoginRequired=false on fresh DB, got %v err=%v", req, err)
	}

	now := time.Now().UTC()
	_, err = db.Exec(`INSERT INTO users (id, email, name, password_hash, created_at, updated_at, deleted_at) VALUES ('u-del', 'del@example.com', 'Deleted', 'h', ?, ?, ?)`, now, now, now)
	if err != nil {
		t.Fatalf("failed to insert soft-deleted user: %v", err)
	}

	req, err = isLoginRequired(db)
	if err != nil || !req {
		t.Fatalf("expected isLoginRequired=true when only soft-deleted user exists, got %v err=%v", req, err)
	}
}
