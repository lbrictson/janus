package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/schema/field"
)

// OauthClient is an MCP client that registered itself with Janus (dynamic client
// registration, RFC 7591). Clients are always public: they have no secret and prove
// themselves with PKCE. A client that identifies itself with a metadata document URL
// is not stored here, its document is fetched when it is needed.
type OauthClient struct {
	ent.Schema
}

// Fields of the OauthClient.
func (OauthClient) Fields() []ent.Field {
	return []ent.Field{
		field.String("client_id").
			Unique().
			Immutable(),
		field.String("name").
			Default(""),
		field.JSON("redirect_uris", []string{}),
		field.Time("created_at").
			Default(time.Now).
			Immutable(),
		field.Time("last_used_at").
			Default(time.Now).
			Comment("Last time somebody was asked to approve this client, clients nobody uses are removed"),
	}
}

// Edges of the OauthClient.
func (OauthClient) Edges() []ent.Edge {
	return nil
}
