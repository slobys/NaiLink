// SPDX-License-Identifier: AGPL-3.0-only
package graphql

import (
	"errors"
	"strings"

	"github.com/graph-gophers/graphql-go"
)

// Use the same resolvers and role checks, but no mutation entry point.
// Operation names, fragments and aliases are handled by the GraphQL parser.
func RouterStartupSchema() (*graphql.Schema, error) {
	schema, err := SchemaString()
	if err != nil {
		return nil, err
	}
	const entry = "mutation: Mutation"
	if strings.Count(schema, entry) != 1 {
		return nil, errors.New("unknown mutation root")
	}
	return graphql.ParseSchema(strings.Replace(schema, entry, "", 1), &resolver{},
		graphql.UseFieldResolvers(), graphql.Directives(&hasRoleDirective{}))
}
