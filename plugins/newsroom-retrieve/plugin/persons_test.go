package plugin

import (
	"testing"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

// Persons count in the CommonMetadata overlap signal exactly like subjects.
func TestMetadataTokenSetCountsPersonsLikeSubjects(t *testing.T) {
	asSubject := metadataTokenSet(&quivrplugin.CommonMetadata{Subjects: []string{"Barack Obama"}})
	asPerson := metadataTokenSet(&quivrplugin.CommonMetadata{Persons: []string{"Barack Obama"}})
	if len(asPerson) == 0 || len(asPerson) != len(asSubject) {
		t.Fatalf("persons tokens %v, subject tokens %v", asPerson, asSubject)
	}
	for tok := range asSubject {
		if !asPerson[tok] {
			t.Fatalf("persons miss token %q: %v", tok, asPerson)
		}
	}
	if got := metadataTokenSet(&quivrplugin.CommonMetadata{Persons: []string{" "}}); got != nil {
		t.Fatalf("blank persons produced tokens %v", got)
	}
}
