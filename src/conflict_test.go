package main

import "testing"

func TestScanConflict(t *testing.T) {
	d := document{Number: "391а", Kind: "asset_writeoff", Title: "Акт № 321 а"}
	reconcileNumbers(&d, "321а")
	d.normalize(d.Kind, 0)
	if d.Number != "" || len(d.Review) == 0 {
		t.Fatal(d)
	}
	d.Number = "0007а"
	reconcileNumbers(&d, "Акт № 0007 а")
	if d.Number != "0007а" {
		t.Fatal(d)
	}
}
