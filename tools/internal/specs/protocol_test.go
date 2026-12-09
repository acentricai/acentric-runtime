package specs

import "testing"

// Every shape of the providers' types is the struct it names, field for field.
func TestProviderShapesAreTheCode(t *testing.T) {
	page, err := ReadPage("../../..", "providers", "types")
	if err != nil {
		t.Fatal(err)
	}
	code, err := ReadProtocolShapes("../../..")
	if err != nil {
		t.Fatal(err)
	}
	for name, b := range Shapes(page) {
		d := Compare(b, code)
		if !d.OK() {
			t.Errorf("%s: found %v, in the code only %v, in the spec only %v", name, d.Found, d.Missing, d.Extra)
		}
	}
}

func TestLowerFirst(t *testing.T) {
	for in, want := range map[string]string{"ID": "id", "CallIDs": "callIDs", "NeedsSQLite": "needsSQLite", "MaxInput": "maxInput", "URL": "url"} {
		if got := lowerFirst(in); got != want {
			t.Errorf("%s: %s, want %s", in, got, want)
		}
	}
}
