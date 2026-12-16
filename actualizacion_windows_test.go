package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestActualizacionWindowsConservaInicioYRecuperaBinarioPrevio(t *testing.T) {
	for _, falla := range []bool{false, true} {
		dir := t.TempDir()
		local := filepath.Join(dir, "instalado.exe")
		inicio := filepath.Join(dir, "inicio.exe")
		nuevo := filepath.Join(dir, "nuevo.exe")
		for ruta, contenido := range map[string]string{local: "previo", inicio: "copia previa", nuevo: "nuevo"} {
			if err := os.WriteFile(ruta, []byte(contenido), 0600); err != nil {
				t.Fatal(err)
			}
		}
		err := aplicarArchivosActualizacion(local, inicio, nuevo, func() error {
			if falla {
				return errors.New("la versión nueva no confirmó disponibilidad")
			}
			return nil
		})
		if (err != nil) != falla {
			t.Fatalf("arranque fallido=%v: %v", falla, err)
		}
		localEsperado, inicioEsperado := "nuevo", "nuevo"
		if falla {
			localEsperado, inicioEsperado = "previo", "copia previa"
		}
		for ruta, contenido := range map[string]string{local: localEsperado, inicio: inicioEsperado} {
			actual, err := os.ReadFile(ruta)
			if err != nil || string(actual) != contenido {
				t.Fatalf("%s tiene %q (%v), necesita %q", ruta, actual, err, contenido)
			}
		}
		if !falla {
			anterior, err := os.ReadFile(local + sufijoBinarioAnterior)
			if err != nil || string(anterior) != "previo" {
				t.Fatalf("no se conservó la versión anterior: %q, %v", anterior, err)
			}
		}
	}
}
