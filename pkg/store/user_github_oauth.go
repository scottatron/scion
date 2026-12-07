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

package store

import (
	"context"
	"errors"
	"time"
)

// ErrGitHubAccountInUse is returned by UpdateUserGitHubOAuth when another Hub
// user already holds an active grant for the same GitHub account.
var ErrGitHubAccountInUse = errors.New("github account already linked to another user")

// UserGitHubOAuth status values (docs/specs/github-oauth-broker-contract.md §2.1).
const (
	GitHubOAuthStatusUnconnected    = "unconnected"
	GitHubOAuthStatusConnected      = "connected"
	GitHubOAuthStatusRevoking       = "revoking"
	GitHubOAuthStatusReauthRequired = "reauth_required"
)

// UserGitHubOAuth is one user's brokered GitHub App OAuth grant. The token
// fields hold secret.ValueCipher ciphertext, never plaintext.
type UserGitHubOAuth struct {
	UserID       string
	Status       string
	StatusReason string
	Generation   int64
	GitHubUserID int64 // 0 when never linked
	GitHubLogin  string
	DisplayName  string
	NoreplyEmail string
	// IssuerAPIBase is the normalized GitHub API base of the OAuth instance
	// that minted the stored tokens; "" means unknown (legacy row).
	IssuerAPIBase         string
	AccessTokenEnc        string
	RefreshTokenEnc       string
	AccessTokenExpiresAt  *time.Time
	RefreshTokenExpiresAt *time.Time
	ConnectedAt           *time.Time
	LastRefreshedAt       *time.Time
	RefreshAttemptStarted *time.Time
	StatusChangedAt       time.Time
	Created               time.Time
	Updated               time.Time
}

// UserGitHubOAuthIdentity is the "last linked account" captured at connect.
type UserGitHubOAuthIdentity struct {
	GitHubUserID int64
	Login        string
	DisplayName  string
	NoreplyEmail string
}

// UserGitHubOAuthTokens is a sealed token pair with expiries.
type UserGitHubOAuthTokens struct {
	// IssuerAPIBase is the normalized API base of the OAuth config that
	// minted this pair; it is written atomically with the tokens.
	IssuerAPIBase    string
	AccessEnc        string
	RefreshEnc       string
	AccessExpiresAt  time.Time
	RefreshExpiresAt time.Time
}

// UserGitHubOAuthCond is the compare-and-swap guard of a patch. The row must
// currently have Generation == Generation and, when Status is non-empty,
// Status == Status.
type UserGitHubOAuthCond struct {
	Generation int64
	Status     string
}

// UserGitHubOAuthPatch describes one transition as a single UPDATE. Nil/false
// fields are left untouched.
type UserGitHubOAuthPatch struct {
	Status         string // empty = unchanged
	StatusReason   *string
	ClearReason    bool
	BumpGeneration bool
	Identity       *UserGitHubOAuthIdentity
	Tokens         *UserGitHubOAuthTokens
	WipeTokens     bool // NULLs both tokens and both expiries
	ConnectedAt    *time.Time
	LastRefreshed  *time.Time
	// RefreshAttemptStarted sets the diagnostic marker; ClearRefreshAttempt
	// clears it.
	RefreshAttemptStarted *time.Time
	ClearRefreshAttempt   bool
}

// UserGitHubOAuthStore persists user GitHub OAuth grants. It is an optional
// store capability (type-asserted by the Hub, like AdvisoryLocker).
type UserGitHubOAuthStore interface {
	// GetUserGitHubOAuth returns the row or ErrNotFound.
	GetUserGitHubOAuth(ctx context.Context, userID string) (*UserGitHubOAuth, error)
	// EnsureUserGitHubOAuth creates an unconnected generation-0 row when none
	// exists and returns the current row. The user must exist.
	EnsureUserGitHubOAuth(ctx context.Context, userID string) (*UserGitHubOAuth, error)
	// UpdateUserGitHubOAuth applies patch iff cond still holds. It reports
	// whether a row was updated (false = lost race; the caller re-reads).
	UpdateUserGitHubOAuth(ctx context.Context, userID string, cond UserGitHubOAuthCond, patch UserGitHubOAuthPatch) (bool, error)
	// ListRevokingUserGitHubOAuth returns rows in status revoking whose
	// status_changed_at is before olderThan.
	ListRevokingUserGitHubOAuth(ctx context.Context, olderThan time.Time) ([]*UserGitHubOAuth, error)
}

// UserGitHubOAuthPayloadScanner exposes the sealed token columns to the
// encryption scan/verify machinery (pkg/hub/encryption_scan.go).
type UserGitHubOAuthPayloadScanner interface {
	// ScanUserGitHubOAuthPayloads returns up to limit user rows' sealed
	// tokens as payloads with ID > afterID, in ascending ID order. IDs are
	// "<user_id>#access" and "<user_id>#refresh"; Scope is
	// ScopeUserGitHubOAuth and ScopeID the user id. Rows without a token
	// yield no payload.
	ScanUserGitHubOAuthPayloads(ctx context.Context, afterID string, limit int) ([]SecretPayload, error)
	// ReplaceUserGitHubOAuthCiphertext replaces one sealed column (kind is
	// "access" or "refresh") iff it still holds old, leaving generation and
	// status untouched. It reports whether a row changed.
	ReplaceUserGitHubOAuthCiphertext(ctx context.Context, userID, kind, old, replacement string) (bool, error)
}

// ScopeUserGitHubOAuth is the SecretPayload scope of user_github_oauth tokens.
const ScopeUserGitHubOAuth = "user_github_oauth"
