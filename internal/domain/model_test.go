package domain

import "testing"

func TestCalculate(t *testing.T) {
	c := Calculate([]Scenario{{Status: Pass}, {Status: Pass}, {Status: Fail}, {Status: Unknown}, {Status: Skipped}})
	if c.Percent == nil || *c.Percent != 50 || c.Skipped != 1 {
		t.Fatalf("unexpected coverage: %+v", c)
	}
	c = Calculate([]Scenario{{Status: Skipped}})
	if c.Percent != nil {
		t.Fatal("all skipped must have undefined coverage")
	}
}
