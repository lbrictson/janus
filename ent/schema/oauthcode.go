package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

// OauthCode is an authorization code: what a user's approval of a client is handed back
// as, to be exchanged once for tokens within a couple of minutes. Only its hash is kept.
type OauthCode struct {
	ent.Schema
}

// Fields of the OauthCode.
func (OauthCode) Fields() []ent.Field {
	return []ent.Field{
		field.String("code_hash").
			Unique().
			Immutable(),
		field.String("client_id").
			Immutable(),
		field.String("client_name").
			Default(""),
		field.String("redirect_uri").
			Immutable(),
		field.String("code_challenge").
			Immutable().
			Comment("PKCE S256 challenge the token request has to answer"),
		field.String("scope").
			Default(""),
		field.String("resource").
			Default(""),
		field.Time("expires_at"),
		field.Time("created_at").
			Default(time.Now).
			Immutable(),
	}
}

// Edges of the OauthCode.
func (OauthCode) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("user", User.Type).
			Ref("oauthCodes").
			Unique().
			Required(),
	}
}

// Indexes of the OauthCode.
func (OauthCode) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("expires_at"),
	}
}
