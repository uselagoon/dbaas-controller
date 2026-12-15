package database

import (
	"strings"
	"testing"
)

func TestDeriveNames(t *testing.T) {
	longNamespace := strings.Repeat("a", 80)
	for _, namespace := range []string{"default", "my-project-main", longNamespace} {
		username, dbname := DeriveNames(namespace, "mariadb")
		if len(username) > maxUsernameLength {
			t.Errorf("username %q has length %d, want at most %d", username, len(username), maxUsernameLength)
		}
		if len(dbname) > maxDatabaseNameLength {
			t.Errorf("dbname %q has length %d, want at most %d", dbname, len(dbname), maxDatabaseNameLength)
		}
		againUser, againDB := DeriveNames(namespace, "mariadb")
		if username != againUser || dbname != againDB {
			t.Errorf("names for namespace %q are not deterministic", namespace)
		}
	}

	userA, dbA := DeriveNames("ns", "one")
	userB, dbB := DeriveNames("ns", "two")
	if userA == userB || dbA == dbB {
		t.Error("different requests in the same namespace must not share names")
	}
	userC, dbC := DeriveNames("other", "one")
	if userA == userC || dbA == dbC {
		t.Error("the same request name in different namespaces must not share names")
	}
}

func TestGeneratePassword(t *testing.T) {
	first, err := GeneratePassword()
	if err != nil {
		t.Fatal(err)
	}
	second, err := GeneratePassword()
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != maxPasswordLength {
		t.Errorf("password has length %d, want %d", len(first), maxPasswordLength)
	}
	if first == second {
		t.Error("two generated passwords must differ")
	}
}

func Test_deriveUsername(t *testing.T) {
	tests := []struct {
		namespace string
		name      string
		want      string
	}{
		{
			namespace: "lagoon-demo-org-main",
			name:      "mariadb",
			want:      "lagoonde_9225357",
		},
		{
			namespace: "lagoon-demo-org-main",
			name:      "mariadb2",
			want:      "lagoonde_ca91fc5",
		},
		{
			namespace: "lagoon-demo-main",
			name:      "database",
			want:      "lagoonde_1b1ab17",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := deriveUsername(tt.namespace, tt.name, hashValue(tt.namespace, tt.name))
			// TODO: update the condition below to compare got with tt.want.
			if got != tt.want {
				t.Errorf("deriveUsername() = %v, want %v", got, tt.want)
			}
		})
	}
}
