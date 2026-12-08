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

package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	"github.com/google/uuid"
)

// UserGitHubOAuth holds one user's GitHub App OAuth (ghu_/ghr_) grant,
// brokered by the Hub. There is one row per Hub user, created lazily on first
// connect and never deleted on disconnect so generation stays monotonic.
//
// user_id is unique and cascades with the user. The access and
// refresh tokens are sealed with the Hub's secret.ValueCipher before they
// reach this schema; they are never stored in plaintext and the refresh token
// never leaves the Hub. github_user_id, github_login and noreply_email are
// retained across disconnect as the "last linked account" so a reconnect
// with a different GitHub account can be refused.
type UserGitHubOAuth struct {
	ent.Schema
}

// Fields of the UserGitHubOAuth.
func (UserGitHubOAuth) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			Immutable(),
		// user_id is the Hub user this grant belongs to (one row per user).
		field.UUID("user_id", uuid.UUID{}).
			Unique().
			Immutable(),
		// status is one of unconnected, connected, revoking, reauth_required.
		field.Enum("status").
			Values("unconnected", "connected", "revoking", "reauth_required").
			Default("unconnected"),
		// status_reason is a machine code, never free text from GitHub.
		field.String("status_reason").
			Optional().
			Nillable(),
		// generation is monotonic and retained across disconnect.
		field.Int64("generation").
			Default(0),
		field.Int64("github_user_id").
			Optional().
			Nillable(),
		field.String("github_login").
			Optional().
			Nillable(),
		field.String("display_name").
			Optional().
			Nillable(),
		field.String("noreply_email").
			Optional().
			Nillable(),
		// issuer_api_base is the normalized GitHub API base of the instance
		// whose OAuth config minted the stored tokens; empty means unknown.
		field.String("issuer_api_base").
			Default(""),
		field.String("access_token_enc").
			Optional().
			Nillable().
			Sensitive(),
		field.String("refresh_token_enc").
			Optional().
			Nillable().
			Sensitive(),
		field.Time("access_token_expires_at").
			Optional().
			Nillable(),
		field.Time("refresh_token_expires_at").
			Optional().
			Nillable(),
		field.Time("connected_at").
			Optional().
			Nillable(),
		field.Time("last_refreshed_at").
			Optional().
			Nillable(),
		// refresh_attempt_started_at is diagnostic only.
		field.Time("refresh_attempt_started_at").
			Optional().
			Nillable(),
		field.Time("status_changed_at").
			Default(time.Now),
		field.Time("created_at").
			Default(time.Now).
			Immutable(),
		field.Time("updated_at").
			Default(time.Now).
			UpdateDefault(time.Now),
	}
}

// Edges of the UserGitHubOAuth.
func (UserGitHubOAuth) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("user", User.Type).
			Ref("github_oauth").
			Field("user_id").
			Unique().
			Required().
			Immutable(),
	}
}

// Indexes of the UserGitHubOAuth.
func (UserGitHubOAuth) Indexes() []ent.Index {
	return []ent.Index{
		// Backs the revoke-retry sweep: only rows still awaiting revocation.
		index.Fields("status").
			Annotations(
				entsql.IndexWhere("status = 'revoking'"),
			),
		// One active Scion user per GitHub account: otherwise disconnecting
		// user A would revoke the app grant that user B holds for the same
		// account. Unconnected rows keep github_user_id as history only.
		index.Fields("github_user_id").
			Unique().
			Annotations(
				entsql.IndexWhere("github_user_id IS NOT NULL AND status IN ('connected', 'revoking', 'reauth_required')"),
			),
	}
}

// Annotations of the UserGitHubOAuth.
func (UserGitHubOAuth) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{
			Table: "user_github_oauth",
			Checks: map[string]string{
				"user_github_oauth_generation_check": "(generation >= 0)",
			},
		},
	}
}
