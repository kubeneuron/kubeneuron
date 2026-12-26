// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"maps"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func vendorSignal(source types.SignalSource, vendor types.AcceleratorVendor) types.Signal {
	sig := signal(types.ClassECCDBE, "n1", "GPU-1")
	sig.Source = source
	sig.Evidence = map[string]string{}
	if vendor != "" {
		sig.Evidence["vendor"] = string(vendor)
	}
	return sig
}

// The first signal of the node's agent that names a vendor writes one row,
// whatever opened the incident. Another signal, of the same or of another
// vendor, changes neither the vendor nor the trail.
func TestVendorFromALaterSignalIsRecordedOnce(t *testing.T) {
	for _, source := range []types.SignalSource{types.SourceAgentEvent, types.SourceAlertmanager, types.SourceManual} {
		for _, dryRun := range []bool{true, false} {
			t.Run(string(source), func(t *testing.T) {
				c, st := newIngestTestController(t)
				ctx := context.Background()
				ingest := func(sig types.Signal) {
					t.Helper()
					if err := c.ingest(ctx, sig); err != nil {
						t.Fatal(err)
					}
				}
				ingest(vendorSignal(source, ""))
				inc := latestIncident(t, c, "n1")
				inc.DryRun = dryRun
				if err := st.WithTx(ctx, func(tx store.Tx) error { return tx.UpdateIncident(ctx, inc) }); err != nil {
					t.Fatal(err)
				}
				// Only the node's agent can name a vendor, and only by an id.
				ingest(vendorSignal(types.SourceAgentEvent, ""))
				ingest(vendorSignal(types.SourceAgentEvent, "Some text of a node"))
				ingest(vendorSignal(types.SourceAlertmanager, types.AcceleratorVendorNVIDIA))
				if got := mustIncident(t, st, inc.ID); got.Vendor != "" || len(entriesOf(trail(t, st, inc.ID), vendorAction)) != 0 {
					t.Fatalf("vendor = %q before the agent named one, rows %s", got.Vendor, dump(entriesOf(trail(t, st, inc.ID), vendorAction)))
				}

				ingest(vendorSignal(types.SourceAgentEvent, types.AcceleratorVendorAMD))
				ingest(vendorSignal(types.SourceAgentEvent, types.AcceleratorVendorAMD))
				ingest(vendorSignal(types.SourceAgentEvent, types.AcceleratorVendorNVIDIA))

				if got := mustIncident(t, st, inc.ID); got.Vendor != types.AcceleratorVendorAMD || got.SignalSeen != 7 {
					t.Fatalf("vendor = %q after %d signals, want amd after 7", got.Vendor, got.SignalSeen)
				}
				rows := entriesOf(trail(t, st, inc.ID), vendorAction)
				if len(rows) != 1 {
					t.Fatalf("rows = %s, want one", dump(rows))
				}
				row := rows[0]
				if row.Actor != "system" || row.FromState != inc.State || row.ToState != inc.State || row.DryRun != dryRun ||
					!maps.Equal(row.Params, map[string]string{"vendor": "amd"}) ||
					row.Result != "The node's own signal names the vendor of this incident's accelerator: amd; the incident had none." {
					t.Fatalf("row = %s", dump(rows))
				}
			})
		}
	}
}

// An incident that opened with a vendor has it from the start.
func TestVendorOfTheOpeningSignalHasNoRowOfItsOwn(t *testing.T) {
	c, st := newIngestTestController(t)
	for range 2 {
		if err := c.ingest(t.Context(), vendorSignal(types.SourceAgentEvent, types.AcceleratorVendorAMD)); err != nil {
			t.Fatal(err)
		}
	}
	inc := latestIncident(t, c, "n1")
	if rows := entriesOf(trail(t, st, inc.ID), vendorAction); inc.Vendor != types.AcceleratorVendorAMD || len(rows) != 0 {
		t.Fatalf("vendor = %q, rows %s; want amd and none", inc.Vendor, dump(rows))
	}
}

// refusesIncidentWrite fails to store the row of an incident.
type refusesIncidentWrite struct {
	store.Store
	err error
}

type refusesIncidentWriteTx struct {
	store.Tx
	err error
}

func (s refusesIncidentWrite) WithTx(ctx context.Context, fn func(store.Tx) error) error {
	return s.Store.WithTx(ctx, func(tx store.Tx) error { return fn(refusesIncidentWriteTx{tx, s.err}) })
}

func (tx refusesIncidentWriteTx) UpdateIncident(context.Context, *types.Incident) error {
	return tx.err
}

// The vendor and its row are stored together or not at all, and the next
// signal then records both.
func TestVendorAndItsRowAreStoredTogether(t *testing.T) {
	failed := errors.New("connection refused")
	for name, refuse := range map[string]func(store.Store) store.Store{
		"row":      func(st store.Store) store.Store { return &refusesRow{Store: st, action: vendorAction, err: failed} },
		"incident": func(st store.Store) store.Store { return refusesIncidentWrite{st, failed} },
	} {
		t.Run(name, func(t *testing.T) {
			c, st := newIngestTestController(t)
			ctx := context.Background()
			if err := c.ingest(ctx, vendorSignal(types.SourceAgentEvent, "")); err != nil {
				t.Fatal(err)
			}
			before := latestIncident(t, c, "n1")
			sig := vendorSignal(types.SourceAgentEvent, types.AcceleratorVendorAMD)
			sig.ObservedAt = time.Now()
			c.store = refuse(st)
			if err := c.ingest(ctx, sig); !errors.Is(err, failed) {
				t.Fatalf("err = %v, want the store's error", err)
			}
			c.store = st
			got := mustIncident(t, st, before.ID)
			if rows := entriesOf(trail(t, st, before.ID), vendorAction); got.Vendor != "" || got.SignalSeen != before.SignalSeen || len(rows) != 0 {
				t.Fatalf("vendor %q, signals %d, rows %s; want nothing stored", got.Vendor, got.SignalSeen, dump(rows))
			}
			if err := c.ingest(ctx, sig); err != nil {
				t.Fatal(err)
			}
			got = mustIncident(t, st, before.ID)
			if rows := entriesOf(trail(t, st, before.ID), vendorAction); got.Vendor != types.AcceleratorVendorAMD || len(rows) != 1 {
				t.Fatalf("vendor %q, rows %s; want amd and one", got.Vendor, dump(rows))
			}
		})
	}
}
