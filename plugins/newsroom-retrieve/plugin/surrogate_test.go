package plugin

import "testing"

func TestSurrogateAssembleThreeBodyZones(t *testing.T) {
	zones := []surrogateZone{
		{label: "[LEAD]: ", text: "un deux trois", capRunes: 7},
		{label: "[MATCH]: ", text: "été été été"},
		{label: "[SUPPORT]: ", text: "quatre cinq six", capRunes: 6},
	}
	const want = "[LEAD]: un deux\n\n[MATCH]: été été\n\n[SUPPORT]: quatre"
	if got := (surrogateOpts{}).assemble(&recordBundle{}, 52, "", 0, zones); got != want {
		t.Fatalf("three body zones: got %q, want %q", got, want)
	}
}
