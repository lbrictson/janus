package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

// Audit holds the schema definition for the Audit entity.
// An audit entry records one thing a person (or an API key, or an app they connected) did. It keeps the names of
// the things it refers to rather than edges to them, so it still reads correctly after
// the user, project or job has been deleted.
type Audit struct {
	ent.Schema
}

// Fields of the Audit.
func (Audit) Fields() []ent.Field {
	return []ent.Field{
		field.Time("created_at").
			Default(time.Now).
			Immutable(),
		field.String("actor_email").
			Default(""),
		field.Int("actor_id").
			Default(0),
		field.String("source").
			Default("web").
			Comment("How the action was made: web, api or mcp"),
		field.String("action").
			Default("").
			Comment("What happened, for example job.run or user.delete"),
		field.String("target_type").
			Default(""),
		field.Int("target_id").
			Default(0),
		field.String("target_name").
			Default(""),
		field.Int("project_id").
			Default(0),
		field.String("project_name").
			Default(""),
		field.Text("details").
			Default(""),
		field.String("ip_address").
			Default(""),
	}
}

// Edges of the Audit.
func (Audit) Edges() []ent.Edge {
	return nil
}

func (Audit) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("created_at"),
		index.Fields("actor_email"),
		index.Fields("action"),
	}
}
