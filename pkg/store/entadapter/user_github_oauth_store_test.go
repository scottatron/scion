// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//go:build !no_sqlite

package entadapter

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/secret/secretenvelope"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/google/uuid"
)

func newUserOAuthTestStore(t *testing.T) (*CompositeStore, string) {
	t.Helper()
	cs := NewCompositeStore(enttest.NewClient(t))
	t.Cleanup(func() { _ = cs.Close() })
	u := &store.User{ID: uuid.NewString(), Email: "o@example.com", DisplayName: "O", Role: "member", Status: "active"}
	if err := cs.CreateUser(context.Background(), u); err != nil {
		t.Fatalf("create user: %v", err)
	}
	return cs, u.ID
}

func TestUserGitHubOAuthStore_CASAndGenerationRetained(t *testing.T) {
	ctx := context.Background()
	cs, uid := newUserOAuthTestStore(t)

	if _, err := cs.GetUserGitHubOAuth(ctx, uid); err != store.ErrNotFound {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
	row, err := cs.EnsureUserGitHubOAuth(ctx, uid)
	if err != nil || row.Status != store.GitHubOAuthStatusUnconnected || row.Generation != 0 {
		t.Fatalf("ensure: %+v %v", row, err)
	}
	if _, err := cs.EnsureUserGitHubOAuth(ctx, uid); err != nil {
		t.Fatalf("ensure is idempotent: %v", err)
	}

	exp := time.Now().Add(8 * time.Hour)
	ok, err := cs.UpdateUserGitHubOAuth(ctx, uid, store.UserGitHubOAuthCond{Generation: 0}, store.UserGitHubOAuthPatch{
		Status: store.GitHubOAuthStatusConnected, BumpGeneration: true,
		Identity: &store.UserGitHubOAuthIdentity{GitHubUserID: 7, Login: "octo", DisplayName: "Octo", NoreplyEmail: "7+octo@users.noreply.github.com"},
		Tokens:   &store.UserGitHubOAuthTokens{AccessEnc: "a", RefreshEnc: "r", AccessExpiresAt: exp, RefreshExpiresAt: exp},
	})
	if err != nil || !ok {
		t.Fatalf("connect: %v %v", ok, err)
	}
	// A stale generation loses the race.
	ok, _ = cs.UpdateUserGitHubOAuth(ctx, uid, store.UserGitHubOAuthCond{Generation: 0}, store.UserGitHubOAuthPatch{BumpGeneration: true})
	if ok {
		t.Fatal("stale CAS must not apply")
	}
	// Wrong status loses too.
	ok, _ = cs.UpdateUserGitHubOAuth(ctx, uid, store.UserGitHubOAuthCond{Generation: 1, Status: store.GitHubOAuthStatusRevoking}, store.UserGitHubOAuthPatch{BumpGeneration: true})
	if ok {
		t.Fatal("status CAS must not apply")
	}
	// Disconnect wipes tokens, keeps identity and generation.
	if ok, _ = cs.UpdateUserGitHubOAuth(ctx, uid, store.UserGitHubOAuthCond{Generation: 1}, store.UserGitHubOAuthPatch{Status: store.GitHubOAuthStatusUnconnected, WipeTokens: true}); !ok {
		t.Fatal("wipe")
	}
	row, _ = cs.GetUserGitHubOAuth(ctx, uid)
	if row.Generation != 1 || row.AccessTokenEnc != "" || row.RefreshTokenEnc != "" || row.GitHubUserID != 7 || row.AccessTokenExpiresAt != nil {
		t.Fatalf("unexpected row after wipe: %+v", row)
	}
}

func TestUserGitHubOAuthStore_ScanAndReplace(t *testing.T) {
	ctx := context.Background()
	cs, uid := newUserOAuthTestStore(t)
	_, _ = cs.EnsureUserGitHubOAuth(ctx, uid)
	if got, _ := cs.ScanUserGitHubOAuthPayloads(ctx, "", 10); len(got) != 0 {
		t.Fatalf("no tokens, no payloads: %v", got)
	}
	exp := time.Now().Add(time.Hour)
	_, _ = cs.UpdateUserGitHubOAuth(ctx, uid, store.UserGitHubOAuthCond{}, store.UserGitHubOAuthPatch{
		BumpGeneration: true, Status: store.GitHubOAuthStatusConnected,
		Tokens: &store.UserGitHubOAuthTokens{AccessEnc: "a", RefreshEnc: "r", AccessExpiresAt: exp, RefreshExpiresAt: exp},
	})
	got, err := cs.ScanUserGitHubOAuthPayloads(ctx, "", 10)
	if err != nil || len(got) != 2 || got[0].ID != uid+"#access" || got[1].ID != uid+"#refresh" || got[0].Scope != store.ScopeUserGitHubOAuth {
		t.Fatalf("scan: %+v %v", got, err)
	}
	rest, _ := cs.ScanUserGitHubOAuthPayloads(ctx, uid+"#access", 10)
	if len(rest) != 1 || rest[0].ID != uid+"#refresh" {
		t.Fatalf("cursor: %+v", rest)
	}
	if ok, _ := cs.ReplaceUserGitHubOAuthCiphertext(ctx, uid, "access", "wrong", "x"); ok {
		t.Fatal("replace must be compare-and-swap")
	}
	if ok, _ := cs.ReplaceUserGitHubOAuthCiphertext(ctx, uid, "access", "a", "a2"); !ok {
		t.Fatal("replace")
	}
	row, _ := cs.GetUserGitHubOAuth(ctx, uid)
	if row.AccessTokenEnc != "a2" || row.Generation != 1 {
		t.Fatalf("replace must not change generation: %+v", row)
	}
}

func TestUserGitHubOAuthStore_EncryptionPolicyFence(t *testing.T) {
	ctx := context.Background()
	cs, uid := newUserOAuthTestStore(t)
	if _, err := cs.EnsureUserGitHubOAuth(ctx, uid); err != nil {
		t.Fatal(err)
	}
	v2 := func(kid string) string {
		return secretenvelope.FormatV2Value(kid, make([]byte, secretenvelope.NonceSize+secretenvelope.TagSize+8))
	}
	exp := time.Now().Add(time.Hour)
	tokens := func(a, r string) *store.UserGitHubOAuthTokens {
		return &store.UserGitHubOAuthTokens{AccessEnc: a, RefreshEnc: r, AccessExpiresAt: exp, RefreshExpiresAt: exp}
	}

	// No policy row: any ciphertext is accepted.
	ok, err := cs.UpdateUserGitHubOAuth(ctx, uid, store.UserGitHubOAuthCond{Generation: 0}, store.UserGitHubOAuthPatch{
		Status: store.GitHubOAuthStatusConnected, BumpGeneration: true, Tokens: tokens("legacy-a", "legacy-r"),
	})
	if err != nil || !ok {
		t.Fatalf("no policy: ok=%v err=%v", ok, err)
	}

	if applied, err := cs.UpdateEncryptionPolicy(ctx, 0, racePolicy(1, "k1")); err != nil || !applied {
		t.Fatalf("policy: %v %v", applied, err)
	}

	ok, err = cs.UpdateUserGitHubOAuth(ctx, uid, store.UserGitHubOAuthCond{Generation: 1}, store.UserGitHubOAuthPatch{Tokens: tokens(v2("k9"), v2("k1"))})
	if !errors.Is(err, store.ErrEncryptionPolicyMismatch) || ok {
		t.Fatalf("disallowed writer kid: ok=%v err=%v", ok, err)
	}
	ok, err = cs.UpdateUserGitHubOAuth(ctx, uid, store.UserGitHubOAuthCond{Generation: 1}, store.UserGitHubOAuthPatch{Tokens: tokens(v2("k1"), v2("k1"))})
	if err != nil || !ok {
		t.Fatalf("allowed writer kid: ok=%v err=%v", ok, err)
	}

	row, _ := cs.GetUserGitHubOAuth(ctx, uid)
	if ok, err := cs.ReplaceUserGitHubOAuthCiphertext(ctx, uid, "access", row.AccessTokenEnc, "plain"); !errors.Is(err, store.ErrEncryptionPolicyMismatch) || ok {
		t.Fatalf("replace with disallowed value: ok=%v err=%v", ok, err)
	}
	if ok, err := cs.ReplaceUserGitHubOAuthCiphertext(ctx, uid, "access", row.AccessTokenEnc, v2("k1")); err != nil || !ok {
		t.Fatalf("replace with allowed value: ok=%v err=%v", ok, err)
	}
}

func TestUserGitHubOAuthStore_GitHubAccountUniqueAmongActiveRows(t *testing.T) {
	ctx := context.Background()
	cs, a := newUserOAuthTestStore(t)
	b := &store.User{ID: uuid.NewString(), Email: "b@example.com", DisplayName: "B", Role: "member", Status: "active"}
	if err := cs.CreateUser(ctx, b); err != nil {
		t.Fatalf("create user: %v", err)
	}
	exp := time.Now().Add(time.Hour)
	connect := func(uid string) (bool, error) {
		if _, err := cs.EnsureUserGitHubOAuth(ctx, uid); err != nil {
			t.Fatalf("ensure: %v", err)
		}
		return cs.UpdateUserGitHubOAuth(ctx, uid, store.UserGitHubOAuthCond{Generation: 0}, store.UserGitHubOAuthPatch{
			Status: store.GitHubOAuthStatusConnected, BumpGeneration: true,
			Identity: &store.UserGitHubOAuthIdentity{GitHubUserID: 7, Login: "octo"},
			Tokens:   &store.UserGitHubOAuthTokens{AccessEnc: "a", RefreshEnc: "r", AccessExpiresAt: exp, RefreshExpiresAt: exp},
		})
	}
	if ok, err := connect(a); err != nil || !ok {
		t.Fatalf("first connect: %v %v", ok, err)
	}
	if _, err := connect(b.ID); !errors.Is(err, store.ErrGitHubAccountInUse) {
		t.Fatalf("second user on the same account: want ErrGitHubAccountInUse, got %v", err)
	}
	// An unconnected row keeps the id only as history, so the account frees up.
	if ok, err := cs.UpdateUserGitHubOAuth(ctx, a, store.UserGitHubOAuthCond{Generation: 1}, store.UserGitHubOAuthPatch{Status: store.GitHubOAuthStatusUnconnected, WipeTokens: true}); err != nil || !ok {
		t.Fatalf("disconnect: %v %v", ok, err)
	}
	if ok, err := connect(b.ID); err != nil || !ok {
		t.Fatalf("connect after release: %v %v", ok, err)
	}
}
