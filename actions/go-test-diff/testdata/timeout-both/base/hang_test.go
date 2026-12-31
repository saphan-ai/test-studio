package demo

import "testing"

func TestHang(t *testing.T) {
	select {}
}
