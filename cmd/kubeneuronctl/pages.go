// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"

	"github.com/spf13/cobra"
)

// listCeiling is how many items a list command reads at most, page by page.
// It is a variable for the tests.
var listCeiling = 10000

// listPageSize is the page size it asks for: the largest the API serves.
const listPageSize = 500

// setPageLimit leaves the server default in effect when --limit is omitted.
func setPageLimit(cmd *cobra.Command, query url.Values) error {
	if !cmd.Flags().Changed("limit") {
		return nil
	}
	limit, err := cmd.Flags().GetInt("limit")
	if err != nil {
		return err
	}
	if limit < 1 || limit > listPageSize {
		return fmt.Errorf("--limit must be in the range 1-%d", listPageSize)
	}
	query.Set("limit", strconv.Itoa(limit))
	return nil
}

// allPages is a list the API serves in pages, read to its end or to
// listCeiling. Fields is the first page's object with the items of every
// page read; next_cursor is in it only when items remain past the ceiling.
type allPages struct {
	Fields map[string]json.RawMessage
	Items  []json.RawMessage
}

// MarshalJSON writes an empty list as "items": [], as the API sends it.
func (p allPages) MarshalJSON() ([]byte, error) {
	list := p.Items
	if list == nil {
		list = []json.RawMessage{}
	}
	items, err := json.Marshal(list)
	if err != nil {
		return nil, err
	}
	fields := make(map[string]json.RawMessage, len(p.Fields)+1)
	for key, value := range p.Fields {
		fields[key] = value
	}
	fields["items"] = items
	return json.Marshal(fields)
}

// readAllPages reads every page of the list at path, filtered by query. A
// page that fails fails the command: no part of the list stands for all of
// it. At the ceiling it says on stderr that more remain; what names the
// items, as in "nodes", and narrow, if not empty, says where to narrow the
// list.
func readAllPages(cmd *cobra.Command, client *client, path string, query url.Values, what, narrow string) (allPages, error) {
	var out allPages
	cursor := ""
	for {
		q := url.Values{}
		for key, values := range query {
			q[key] = values
		}
		q.Set("limit", strconv.Itoa(min(listPageSize, listCeiling-len(out.Items))))
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		var page map[string]json.RawMessage
		if err := holdsShape(client.do("GET", path+"?"+q.Encode(), nil, &page), "GET", path, "page of "+what); err != nil {
			return allPages{}, err
		}
		var items []json.RawMessage
		if raw, ok := page["items"]; ok {
			if err := json.Unmarshal(raw, &items); err != nil {
				return allPages{}, fmt.Errorf("GET %s: items: %w"+otherServerHint, path, err)
			}
		}
		cursor = ""
		if raw, ok := page["next_cursor"]; ok {
			if err := json.Unmarshal(raw, &cursor); err != nil {
				return allPages{}, fmt.Errorf("GET %s: next_cursor: %w"+otherServerHint, path, err)
			}
		}
		if out.Fields == nil {
			out.Fields = page
		}
		delete(out.Fields, "items")
		delete(out.Fields, "next_cursor")
		out.Items = append(out.Items, items...)
		if cursor == "" {
			return out, nil
		}
		if len(out.Items) >= listCeiling {
			out.Fields["next_cursor"] = page["next_cursor"]
			notice := fmt.Sprintf("showing the first %d %s; more remain, and this command does not list them.", len(out.Items), what)
			if narrow != "" {
				notice += " " + narrow
			}
			_, _ = fmt.Fprintln(cmd.ErrOrStderr(), notice)
			return out, nil
		}
	}
}
