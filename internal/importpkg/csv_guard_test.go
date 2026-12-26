package importpkg

import "testing"

// An export's apostrophe in front of a formula character comes off when the
// file is read back, so an export imported again gives back what it held.
func TestCSVReadTakesTheFormulaGuardOff(t *testing.T) {
	header, rows, err := ParseCSVRows([]byte("name,note\n'=1+1,it's fine\n'-2+3,'@x\n"))
	if err != nil {
		t.Fatal(err)
	}
	if header[0] != "name" || len(rows) != 2 {
		t.Fatalf("header %v rows %v", header, rows)
	}
	for i, want := range [][2]string{{"=1+1", "it's fine"}, {"-2+3", "@x"}} {
		if rows[i].Cells["name"] != want[0] || rows[i].Cells["note"] != want[1] {
			t.Errorf("row %d = %v, want %v", i, rows[i], want)
		}
	}
}
