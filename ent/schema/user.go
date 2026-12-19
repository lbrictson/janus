package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"time"
)

// User holds the schema definition for the User entity.
type User struct {
	ent.Schema
}

// Fields of the User.
func (User) Fields() []ent.Field {
	return []ent.Field{
		field.String("email").Unique(),
		field.Bytes("encrypted_password"),
		field.Bool("admin").Default(false),
		field.Time("created_at").Immutable().Default(time.Now),
		field.Time("updated_at").Default(time.Now).UpdateDefault(time.Now),
		field.String("api_key").Unique(),
		field.Bool("must_change_password").Default(true),
		field.Bool("is_sso").Default(false),
	}
}

// Edges of the User.
func (User) Edges() []ent.Edge {
	return []ent.Edge{
		edge.To("projectUsers", ProjectUser.Type).Annotations(entsql.Annotation{
			OnDelete: entsql.Cascade}),
		// Deleting a user takes away every app they connected
		edge.To("oauthGrants", OauthGrant.Type).Annotations(entsql.Annotation{
			OnDelete: entsql.Cascade}),
		edge.To("oauthCodes", OauthCode.Type).Annotations(entsql.Annotation{
			OnDelete: entsql.Cascade}),
	}
}
