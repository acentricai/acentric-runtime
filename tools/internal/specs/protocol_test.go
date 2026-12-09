package specs

import "testing"

// Every shape of an area's types is the struct it names, field for field.
func TestShapesAreTheCode(t *testing.T) {
	code, err := ReadProtocolShapes("../../..")
	if err != nil {
		t.Fatal(err)
	}
	for _, area := range []string{"providers", "machines"} {
		page, err := ReadPage("../../..", area, "types")
		if err != nil {
			t.Fatal(err)
		}
		shapes := Shapes(page)
		if len(shapes) == 0 {
			t.Errorf("%s: no shapes", area)
		}
		for name, b := range shapes {
			d := Compare(b, code)
			if !d.OK() {
				t.Errorf("%s: %s: found %v, in the code only %v, in the spec only %v", area, name, d.Found, d.Missing, d.Extra)
			}
		}
	}
}

// An area is found from the specs' README, whether it links the area's file or its folder.
func TestAreaNamesFindTheProviders(t *testing.T) {
	names := AreaNames("../../..")
	for _, want := range []string{"providers", "machines", "server"} {
		found := false
		for _, n := range names {
			found = found || n == want
		}
		if !found {
			t.Errorf("%s is not among the areas %v", want, names)
		}
	}
	if a, ok := ReadArea("../../..", "providers"); !ok || len(a.Pages) == 0 {
		t.Fatalf("the providers area has no pages: %+v", a)
	}
}
