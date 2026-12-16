package main

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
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
			copia, err := os.ReadFile(inicio)
			if err != nil || string(copia) != "copia previa" {
				t.Fatalf("Inicio se cambió antes de confirmar disponibilidad: %q, %v", copia, err)
			}
			if _, err := os.Stat(local + sufijoMarcadorTraspaso); err != nil {
				t.Fatalf("falta marcador durable durante la espera: %v", err)
			}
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

func TestTraspasoPuedeRecuperarseCuandoElCandidatoYaSalio(t *testing.T) {
	ejecutable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	comando := comandoAgenteOculto(ejecutable, "-test.run=^$")
	if err := comando.Start(); err != nil {
		t.Fatal(err)
	}
	terminado, err := esperarMarcaActualizacion(comando, filepath.Join(t.TempDir(), "agent-ready"), 5*time.Second)
	if err == nil {
		t.Fatal("un proceso que salió sin confirmar disponibilidad fue aceptado")
	}
	select {
	case <-terminado:
	default:
		t.Fatal("el proceso de prueba no terminó")
	}
	if err := detenerCandidatoActualizacion(comando, terminado); err != nil {
		t.Fatalf("se rechazó recuperar aunque el candidato terminó: %v", err)
	}
}

func TestReintentaRecuperacionSoloCuandoWindowsTieneOcupadoElDestino(t *testing.T) {
	for _, caso := range []struct {
		err      error
		intentos int
	}{
		{syscall.Errno(32), 2}, // ERROR_SHARING_VIOLATION
		{syscall.Errno(33), 2}, // ERROR_LOCK_VIOLATION
		{syscall.ERROR_ACCESS_DENIED, 1},
	} {
		intentos := 0
		err := reemplazarBinarioParaRecuperar("temporal", "instalado", func(_, _ string) error {
			intentos++
			if intentos == 1 {
				return caso.err
			}
			return nil
		})
		if intentos != caso.intentos || (err == nil) != (caso.intentos == 2) {
			t.Fatalf("error %v: intentos=%d, resultado=%v", caso.err, intentos, err)
		}
	}
}

func TestRecuperarActualizacionInterrumpidaDesdeInicio(t *testing.T) {
	dir := t.TempDir()
	local := filepath.Join(dir, "instalado.exe")
	for ruta, contenido := range map[string]string{
		local: "nuevo incompleto", local + sufijoBinarioAnterior: "anterior sano",
		local + sufijoMarcadorTraspaso: "pendiente",
	} {
		if err := os.WriteFile(ruta, []byte(contenido), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := aplicarArchivosActualizacion(local, filepath.Join(dir, "inicio.exe"), local, func() error {
		t.Fatal("se inició otra actualización con una pendiente de recuperar")
		return nil
	}); err == nil {
		t.Fatal("se aceptó reemplazar el respaldo mientras seguía pendiente el traspaso")
	}
	for i := 0; i < 2; i++ {
		if err := recuperarActualizacionInterrumpida(local); err != nil {
			t.Fatal(err)
		}
	}
	for _, ruta := range []string{local, local + sufijoBinarioAnterior} {
		datos, err := os.ReadFile(ruta)
		if err != nil || string(datos) != "anterior sano" {
			t.Fatalf("recuperación incompleta en %s: %q %v", ruta, datos, err)
		}
	}
	if _, err := os.Stat(local + sufijoMarcadorTraspaso); !os.IsNotExist(err) {
		t.Fatal("la recuperación no retiró el marcador pendiente")
	}
}
