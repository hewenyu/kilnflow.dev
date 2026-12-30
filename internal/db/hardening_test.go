package db

import "testing"

func TestHasMaxConnsParam(t *testing.T) {
	t.Parallel()
	cases := []struct {
		raw  string
		want bool
	}{
		{"postgres://u:pool_max_conns@127.0.0.1/db", false},
		{"postgres://u:p@127.0.0.1/pool_max_conns", false},
		{"postgres://u:p@127.0.0.1/db?pool_max_conns=8", true},
		{"host=127.0.0.1 dbname=pool_max_conns", false},
		{"host=127.0.0.1 dbname=db pool_max_conns=4", true},
		{"host=127.0.0.1 password='my pool_max_conns=1 secret' dbname=db", false},
		{"host=127.0.0.1 pool_max_conns = 8", true},
		{"host=127.0.0.1 pool_max_conns='8'", true},
	}
	for _, tc := range cases {
		if got := hasMaxConnsParam(tc.raw); got != tc.want {
			t.Errorf("hasMaxConnsParam(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}
}
