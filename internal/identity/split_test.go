package identity

import "testing"

func TestPythonSplitHash(t *testing.T) {
	practice := []string{"D02", "D01"}
	lock := SplitLock(practice, []string{"H01"}, map[string]string{"D01": "订单", "D02": "two", "H01": "hold"})
	if lock["hash"] != "d8083ffeb0420aa51e7c512049354b210504e275cd8b931e06a6f2fad902dfca" || practice[0] != "D02" {
		t.Fatal(lock)
	}
}
