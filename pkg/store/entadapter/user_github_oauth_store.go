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

package entadapter

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/usergithuboauth"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// UserGitHubOAuthStore implements store.UserGitHubOAuthStore using Ent.
type UserGitHubOAuthStore struct {
	client *ent.Client
}

// NewUserGitHubOAuthStore creates an Ent-backed UserGitHubOAuthStore.
func NewUserGitHubOAuthStore(client *ent.Client) *UserGitHubOAuthStore {
	return &UserGitHubOAuthStore{client: client}
}

func derefOrZero[T any](p *T) (v T) {
	if p != nil {
		v = *p
	}
	return v
}

func entUserGitHubOAuthToStore(r *ent.UserGitHubOAuth) *store.UserGitHubOAuth {
	return &store.UserGitHubOAuth{
		UserID:                r.UserID.String(),
		Status:                string(r.Status),
		StatusReason:          derefOrZero(r.StatusReason),
		Generation:            r.Generation,
		GitHubUserID:          derefOrZero(r.GithubUserID),
		GitHubLogin:           derefOrZero(r.GithubLogin),
		DisplayName:           derefOrZero(r.DisplayName),
		NoreplyEmail:          derefOrZero(r.NoreplyEmail),
		AccessTokenEnc:        derefOrZero(r.AccessTokenEnc),
		RefreshTokenEnc:       derefOrZero(r.RefreshTokenEnc),
		AccessTokenExpiresAt:  r.AccessTokenExpiresAt,
		RefreshTokenExpiresAt: r.RefreshTokenExpiresAt,
		ConnectedAt:           r.ConnectedAt,
		LastRefreshedAt:       r.LastRefreshedAt,
		RefreshAttemptStarted: r.RefreshAttemptStartedAt,
		StatusChangedAt:       r.StatusChangedAt,
		Created:               r.CreatedAt,
		Updated:               r.UpdatedAt,
	}
}

// GetUserGitHubOAuth returns the row for userID or store.ErrNotFound.
func (s *UserGitHubOAuthStore) GetUserGitHubOAuth(ctx context.Context, userID string) (*store.UserGitHubOAuth, error) {
	uid, err := parseGetID(userID)
	if err != nil {
		return nil, err
	}
	r, err := s.client.UserGitHubOAuth.Query().Where(usergithuboauth.UserIDEQ(uid)).Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, store.ErrNotFound
		}
		return nil, fmt.Errorf("query user github oauth: %w", err)
	}
	return entUserGitHubOAuthToStore(r), nil
}

// EnsureUserGitHubOAuth inserts an unconnected row if none exists.
func (s *UserGitHubOAuthStore) EnsureUserGitHubOAuth(ctx context.Context, userID string) (*store.UserGitHubOAuth, error) {
	uid, err := parseUUID(userID)
	if err != nil {
		return nil, err
	}
	err = s.client.UserGitHubOAuth.Create().SetUserID(uid).
		OnConflictColumns(usergithuboauth.FieldUserID).DoNothing().Exec(ctx)
	// DoNothing reports sql.ErrNoRows through ent when the row already exists.
	if err != nil && !ent.IsNotFound(err) && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("ensure user github oauth: %w", err)
	}
	return s.GetUserGitHubOAuth(ctx, userID)
}

// UpdateUserGitHubOAuth applies one CAS-guarded transition.
func (s *UserGitHubOAuthStore) UpdateUserGitHubOAuth(ctx context.Context, userID string, cond store.UserGitHubOAuthCond, p store.UserGitHubOAuthPatch) (bool, error) {
	uid, err := parseUUID(userID)
	if err != nil {
		return false, err
	}
	now := time.Now()
	u := s.client.UserGitHubOAuth.Update().
		Where(usergithuboauth.UserIDEQ(uid), usergithuboauth.GenerationEQ(cond.Generation))
	if cond.Status != "" {
		u.Where(usergithuboauth.StatusEQ(usergithuboauth.Status(cond.Status)))
	}
	if p.Status != "" {
		st := usergithuboauth.Status(p.Status)
		if err := usergithuboauth.StatusValidator(st); err != nil {
			return false, fmt.Errorf("%w: %v", store.ErrInvalidInput, err)
		}
		u.SetStatus(st).SetStatusChangedAt(now)
	}
	if p.StatusReason != nil {
		u.SetStatusReason(*p.StatusReason)
	}
	if p.ClearReason {
		u.ClearStatusReason()
	}
	if p.BumpGeneration {
		u.AddGeneration(1)
	}
	if id := p.Identity; id != nil {
		u.SetGithubUserID(id.GitHubUserID).SetGithubLogin(id.Login).
			SetDisplayName(id.DisplayName).SetNoreplyEmail(id.NoreplyEmail)
	}
	if t := p.Tokens; t != nil {
		u.SetAccessTokenEnc(t.AccessEnc).SetRefreshTokenEnc(t.RefreshEnc).
			SetAccessTokenExpiresAt(t.AccessExpiresAt).SetRefreshTokenExpiresAt(t.RefreshExpiresAt)
	}
	if p.WipeTokens {
		u.ClearAccessTokenEnc().ClearRefreshTokenEnc().
			ClearAccessTokenExpiresAt().ClearRefreshTokenExpiresAt()
	}
	if p.ConnectedAt != nil {
		u.SetConnectedAt(*p.ConnectedAt)
	}
	if p.LastRefreshed != nil {
		u.SetLastRefreshedAt(*p.LastRefreshed)
	}
	if p.RefreshAttemptStarted != nil {
		u.SetRefreshAttemptStartedAt(*p.RefreshAttemptStarted)
	}
	if p.ClearRefreshAttempt {
		u.ClearRefreshAttemptStartedAt()
	}
	n, err := u.Save(ctx)
	if err != nil {
		return false, fmt.Errorf("update user github oauth: %w", err)
	}
	return n > 0, nil
}

// ListRevokingUserGitHubOAuth returns revoking rows older than olderThan.
func (s *UserGitHubOAuthStore) ListRevokingUserGitHubOAuth(ctx context.Context, olderThan time.Time) ([]*store.UserGitHubOAuth, error) {
	rows, err := s.client.UserGitHubOAuth.Query().
		Where(usergithuboauth.StatusEQ(usergithuboauth.StatusRevoking), usergithuboauth.StatusChangedAtLT(olderThan)).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("list revoking user github oauth: %w", err)
	}
	out := make([]*store.UserGitHubOAuth, 0, len(rows))
	for _, r := range rows {
		out = append(out, entUserGitHubOAuthToStore(r))
	}
	return out, nil
}
