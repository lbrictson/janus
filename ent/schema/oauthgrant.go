package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

// OauthGrant is one user's approval of one client: a "connected app". It holds the hashes
// of the access token and refresh token currently issued for it, never the tokens. Deleting
// the grant is how access is taken away.
type OauthGrant struct {
	ent.Schema
}

// Fields of the OauthGrant.
func (OauthGrant) Fields() []ent.Field {
	return []ent.Field{
		field.String("client_id"),
		field.String("client_name").
			Default(""),
		field.String("scope").
			Default(""),
		field.String("resource").
			Default("").
			Comment("The MCP endpoint the tokens were issued for"),
		field.String("access_token_hash").
			Unique(),
		field.Time("access_expires_at"),
		field.String("refresh_token_hash").
			Unique(),
		field.String("previous_refresh_token_hash").
			Default("").
			Comment("The refresh token this one replaced. Seeing it again means a token was copied, and the grant is revoked"),
		field.Time("refresh_expires_at"),
		field.Time("created_at").
			Default(time.Now).
			Immutable(),
		field.Time("last_used_at").
			Default(time.Now),
	}
}

// Edges of the OauthGrant.
func (OauthGrant) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("user", User.Type).
			Ref("oauthGrants").
			Unique().
			Required(),
	}
}

// Indexes of the OauthGrant.
func (OauthGrant) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("previous_refresh_token_hash"),
		index.Fields("refresh_expires_at"),
		index.Fields("client_id"),
	}
}
