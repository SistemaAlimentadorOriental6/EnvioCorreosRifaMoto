package main

import (
	"bytes"
	"net/mail"
	"path/filepath"
	"testing"
)

func TestAsignar(t *testing.T) {
	numeros, err := asignar(1000)
	if err != nil {
		t.Fatal(err)
	}
	vistos := map[string]bool{}
	for _, n := range numeros {
		if len(n) != 3 || vistos[n] {
			t.Fatalf("número inválido o repetido: %q", n)
		}
		vistos[n] = true
	}
	if _, err := asignar(1001); err == nil {
		t.Fatal("con más de 1000 personas debe fallar")
	}
}

func TestPendientes(t *testing.T) {
	db, err := abrirDB(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	personas := []persona{{"A", "a@b.co", "001"}, {"B", "b@b.co", "002"}}
	if _, err := db.Exec(`INSERT INTO enviados VALUES ('a@b.co', '001', '2026-12-23T20:00:00-05:00')`); err != nil {
		t.Fatal(err)
	}
	faltan, err := pendientes(db, personas)
	if err != nil || len(faltan) != 1 || faltan[0].correo != "b@b.co" {
		t.Fatalf("faltan = %v, err = %v", faltan, err)
	}
}

func TestMensaje(t *testing.T) {
	msg := mensaje(persona{nombre: "PEÑA <X>", numero: "007"}, "a@b.co", []byte("jpg"))
	m, err := mail.ReadMessage(bytes.NewReader(msg))
	if err != nil {
		t.Fatal(err)
	}
	if m.Header.Get("To") != "a@b.co" {
		t.Fatalf("To = %q", m.Header.Get("To"))
	}
}
