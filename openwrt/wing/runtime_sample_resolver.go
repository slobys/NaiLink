// SPDX-License-Identifier: AGPL-3.0-only
package general

import "github.com/graph-gophers/graphql-go"

func (r *RuntimeOverviewResolver) ConnectionsAt() *graphql.Time {
	if r.Overview.ConnectionsAt.IsZero() {
		return nil
	}
	return &graphql.Time{Time: r.Overview.ConnectionsAt}
}

func (r *RuntimeOverviewResolver) TotalsAt() *graphql.Time {
	if r.Overview.TotalsAt.IsZero() {
		return nil
	}
	return &graphql.Time{Time: r.Overview.TotalsAt}
}
