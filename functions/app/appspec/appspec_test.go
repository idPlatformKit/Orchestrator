package appspec

import (
	"fmt"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestExpand(t *testing.T) {
	defined := map[string]string{"A": "1", "B": "two"}
	for in, want := range map[string]string{
		"plain":           "plain",
		"$(A)-$(B)":       "1-two",
		"$(UNDEFINED)":    "$(UNDEFINED)",
		"$$(A)":           "$(A)",
		"cost: $5":        "cost: $5",
		"$$":              "$",
		"$(A":             "$(A",
		"end$":            "end$",
		"echo $$(HOME)/x": "echo $(HOME)/x",
	} {
		if got := Expand(in, defined); got != want {
			t.Errorf("Expand(%q) = %q, want %q", in, got, want)
		}
	}
}

// The values a container gets, from what ResolveEnv writes: the same as the
// kubelet would give it in the cluster.
func TestValues(t *testing.T) {
	services := map[string]Service{"db": {Type: "postgres"}}
	vars, _, err := ResolveEnv(map[string]string{
		"DATABASE_URL": "${services.db.url}",
		"PGHOST":       "${services.db.host}",
		"SHELL_ESCAPE": "echo $(HOME)",
	}, services)
	if err != nil {
		t.Fatal(err)
	}
	conn := map[string]string{"host": "127.0.0.1", "port": "5432", "dbname": "orders", "username": "orders", "password": "dev"}
	got, err := Values(vars, func(k ServiceKey) (string, error) {
		if k.Service != "db" {
			return "", fmt.Errorf("no service %s", k.Service)
		}
		return conn[k.Key], nil
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"IDPK_DB_DBNAME=orders",
		"IDPK_DB_HOST=127.0.0.1",
		"IDPK_DB_PASSWORD=dev",
		"IDPK_DB_PORT=5432",
		"IDPK_DB_USERNAME=orders",
		"DATABASE_URL=postgres://orders:dev@127.0.0.1:5432/orders",
		"PGHOST=127.0.0.1",
		"SHELL_ESCAPE=echo $(HOME)",
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("(-want +got):\n%s", diff)
	}
}
