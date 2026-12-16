package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// transporteDeActualizacion evita red real y deja observar el límite de confianza del cliente.
type transporteDeActualizacion func(*http.Request) (*http.Response, error)

func (f transporteDeActualizacion) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func respuestaGitHub(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func releaseDePrueba(tag, digest, downloadURL string, size int, pre bool) string {
	return fmt.Sprintf(`{"tag_name":%q,"draft":false,"prerelease":%t,"assets":[{"name":"ComercioCityPrint.exe","state":"uploaded","size":%d,"digest":%q,"browser_download_url":%q}]}`, tag, pre, size, digest, downloadURL)
}

func TestUltimaReleaseRespetaVersionEstableYActivoFijo(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	direccion := "https://github.com/lucasgonzz/comerciocity-print-agent/releases/download/v1.2.10/ComercioCityPrint.exe"
	casos := []struct {
		nombre, tag, local, digest, url string
		tamano                          int
		previa, hayVersion, daError     bool
	}{
		{"salto numérico", "v1.2.10", "v1.2.9", digest, direccion, 9, false, true, false},
		{"igual", "v1.2.10", "v1.2.10", "", "", 0, false, false, false},
		{"no baja versión", "v1.2.10", "v1.3.0", "", "", 0, false, false, false},
		{"pre-release", "v1.2.10", "v1.2.9", digest, direccion, 9, true, false, true},
		{"tag no canónico", "v1.02.10", "v1.2.9", digest, direccion, 9, false, false, true},
		{"default local sin versión", "v1.2.10", "dev", digest, direccion, 9, false, false, true},
		{"falta digest oficial", "v1.2.10", "v1.2.9", "", direccion, 9, false, false, true},
		{"digest corto", "v1.2.10", "v1.2.9", "sha256:5a", direccion, 9, false, false, true},
		{"otro repo", "v1.2.10", "v1.2.9", digest, strings.Replace(direccion, "lucasgonzz", "otro", 1), 9, false, false, true},
		{"otro dominio", "v1.2.10", "v1.2.9", digest, strings.Replace(direccion, "github.com", "github.com.invalid", 1), 9, false, false, true},
		{"activo demasiado grande", "v1.2.10", "v1.2.9", digest, direccion, 256 << 20, false, false, true},
	}
	for _, caso := range casos {
		t.Run(caso.nombre, func(t *testing.T) {
			cliente := &http.Client{Transport: transporteDeActualizacion(func(req *http.Request) (*http.Response, error) {
				if req.URL.String() != "https://api.github.com/repos/lucasgonzz/comerciocity-print-agent/releases/latest" {
					t.Fatalf("API de actualizaciones no fija: %s", req.URL)
				}
				if req.Header.Get("X-Print-Agent-Token") != "" || req.Header.Get("Authorization") != "" {
					t.Fatal("credenciales del comercio en la consulta de release")
				}
				return respuestaGitHub(200, releaseDePrueba(caso.tag, caso.digest, caso.url, caso.tamano, caso.previa)), nil
			})}
			r, err := buscarActivoDeActualizacion(context.Background(), cliente, caso.local)
			if (err != nil) != caso.daError || (r != nil) != caso.hayVersion {
				t.Fatalf("activo=%v error=%v", r, err)
			}
		})
	}
}

func TestDescargaVerificaTamañoYDigest(t *testing.T) {
	const contenido = "MZ-agente-de-prueba"
	firma := sha256.Sum256([]byte(contenido))
	activo := activoActualizacion{
		URL:  "https://github.com/lucasgonzz/comerciocity-print-agent/releases/download/v1.2.10/ComercioCityPrint.exe",
		Size: int64(len(contenido)), Digest: hex.EncodeToString(firma[:]), Tag: "v1.2.10",
	}
	for _, prueba := range []struct {
		nombre, datos string
		acepta        bool
	}{
		{"correcto", contenido, true},
		{"truncado", contenido[:len(contenido)-1], false},
		{"sobrante", contenido + "!", false},
		{"tamaño correcto contenido incorrecto", "MZ?" + contenido[3:], false},
	} {
		t.Run(prueba.nombre, func(t *testing.T) {
			cliente := &http.Client{Transport: transporteDeActualizacion(func(req *http.Request) (*http.Response, error) {
				if req.Header.Get("X-Print-Agent-Token") != "" || req.URL.String() != activo.URL {
					t.Fatal("descarga fuera de contrato")
				}
				return respuestaGitHub(200, prueba.datos), nil
			})}
			destino := filepath.Join(t.TempDir(), "nuevo.exe")
			err := descargarActivoDeActualizacion(context.Background(), cliente, activo, destino)
			if (err == nil) != prueba.acepta {
				t.Fatalf("error=%v", err)
			}
			datos, err := os.ReadFile(destino)
			if prueba.acepta && (err != nil || string(datos) != contenido) {
				t.Fatalf("el activo válido no quedó íntegro: %v", err)
			}
			if !prueba.acepta && !os.IsNotExist(err) {
				t.Fatal("quedó en disco un ejecutable inválido")
			}
		})
	}
}

func TestRedireccionDeDescargaSoloHTTPSYCDNOficial(t *testing.T) {
	const origen = "https://github.com/lucasgonzz/comerciocity-print-agent/releases/download/v1.2.10/ComercioCityPrint.exe"
	anterior, _ := http.NewRequest("GET", origen, nil)
	for destino, espera := range map[string]bool{
		"https://release-assets.githubusercontent.com/descarga?firma=ef": true,
		"https://objects.githubusercontent.com/descarga":                 true,
		"https://github.com/otro/repo/releases/download/v1.2.10/a.exe":   false,
		"https://release-assets.githubusercontent.com.evil.test/archivo": false,
		"http://release-assets.githubusercontent.com/archivo":            false,
		"https://otro@release-assets.githubusercontent.com/archivo":      false,
	} {
		req, _ := http.NewRequest("GET", destino, nil)
		if ok := validarRedirectDeActualizacion(req, []*http.Request{anterior}) == nil; ok != espera {
			t.Errorf("redirección %s aceptada=%v, se esperaba=%v", destino, ok, espera)
		}
	}
}

func TestBackoffDeGitHubRespetaRetryAfter(t *testing.T) {
	ahora := time.Now().Truncate(time.Second)
	resp := respuestaGitHub(429, "")
	resp.Header.Set("Retry-After", "120")
	if obtenido := esperaPorLimiteGitHub(resp, ahora); obtenido != 2*time.Minute {
		t.Fatalf("espera 429=%v", obtenido)
	}
	resp.StatusCode = 403
	resp.Header.Del("Retry-After")
	resp.Header.Set("X-RateLimit-Reset", fmt.Sprint(ahora.Add(3*time.Minute).Unix()))
	if obtenido := esperaPorLimiteGitHub(resp, ahora); obtenido != 3*time.Minute {
		t.Fatalf("espera 403=%v", obtenido)
	}
}

func TestSeñalConsumidaIgnoradaYConsultaDePreparacionAsincrona(t *testing.T) {
	ctx, cancelar := context.WithCancel(context.Background())
	defer cancelar()
	inicio := time.Unix(100, 0)
	entrada := make(chan struct{}, 1)
	esperar := make(chan struct{})
	guardada := make(chan string, 1)
	a := nuevoCoordinadorActualizacion(
		ctx,
		firmaDeSeñal("vieja"),
		func(context.Context) (*candidatoActualizacion, error) {
			entrada <- struct{}{}
			<-esperar
			return nil, nil
		},
		func(string, *candidatoActualizacion) error { t.Error("no hay actualización"); return nil },
		func(señal string) error { guardada <- señal; return nil },
		func() time.Duration { return 5 * time.Second },
	)
	a.avisar("vieja", inicio)
	if a.aprovecharColaVacia(inicio.Add(time.Minute)) {
		t.Fatal("una señal consumida no debe reiniciar el proceso")
	}
	select {
	case <-entrada:
		t.Fatal("la señal consumida consultó a GitHub")
	default:
	}

	a.avisar("nueva", inicio)
	if a.aprovecharColaVacia(inicio.Add(4 * time.Second)) {
		t.Fatal("reinicio antes de la espera inicial")
	}
	select {
	case <-entrada:
		t.Fatal("se omitió la espera inicial")
	default:
	}
	listo := make(chan bool, 1)
	go func() { listo <- a.aprovecharColaVacia(inicio.Add(5 * time.Second)) }()
	select {
	case debeSalir := <-listo:
		if debeSalir {
			t.Fatal("preparar no implica reiniciar")
		}
	case <-time.After(time.Second):
		t.Fatal("el sondeo esperó a la descarga")
	}
	select {
	case <-entrada:
	case <-time.After(time.Second):
		t.Fatal("no se inició la preparación")
	}
	close(esperar)
	select {
	case señal := <-guardada:
		if señal != firmaDeSeñal("nueva") {
			t.Fatalf("se guardó una señal equivocada: %q", señal)
		}
	case <-time.After(time.Second):
		t.Fatal("no se persistió que el equipo ya tiene la última versión")
	}
}

func TestSenalExigeHeartbeatRecienteAntesDelHandoff(t *testing.T) {
	ctx, cancelar := context.WithCancel(context.Background())
	defer cancelar()
	inicio := time.Now()
	puesta := make(chan struct{}, 1)
	aplicada := make(chan struct{}, 1)
	a := nuevoCoordinadorActualizacion(
		ctx,
		"",
		func(context.Context) (*candidatoActualizacion, error) {
			puesta <- struct{}{}
			return &candidatoActualizacion{}, nil
		},
		func(string, *candidatoActualizacion) error { aplicada <- struct{}{}; return nil },
		func(string) error { t.Error("la señal se consume al relanzar, no al preparar"); return nil },
		func() time.Duration { return 0 },
	)
	a.avisar("deploy", inicio)
	a.aprovecharColaVacia(inicio)
	select {
	case <-puesta:
	case <-time.After(time.Second):
		t.Fatal("no se preparó el candidato")
	}
	for _, instante := range []time.Time{inicio.Add(5 * time.Minute), inicio.Add(6 * time.Minute)} {
		if a.aprovecharColaVacia(instante) {
			t.Fatal("handoff sin un heartbeat reciente")
		}
	}
	a.avisar("deploy", inicio.Add(7*time.Minute))
	deadline := time.Now().Add(time.Second)
	for !a.aprovecharColaVacia(inicio.Add(7 * time.Minute)) {
		if time.Now().After(deadline) {
			t.Fatal("una confirmación reciente debía habilitar el handoff")
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case <-aplicada:
	default:
		t.Fatal("el sondeo no lanzó el aplicador")
	}
}

func TestConfirmacionTieneQueSerPosteriorALaDescargaYConservarCandidato(t *testing.T) {
	ctx, cancelar := context.WithCancel(context.Background())
	defer cancelar()
	preparaciones := 0
	a := nuevoCoordinadorActualizacion(
		ctx, "",
		func(context.Context) (*candidatoActualizacion, error) {
			preparaciones++
			return &candidatoActualizacion{}, nil
		},
		func(string, *candidatoActualizacion) error { return nil },
		func(string) error { t.Error("no se consume preparando"); return nil },
		func() time.Duration { return 0 },
	)
	inicio := time.Now()
	a.avisar("deploy", inicio)
	a.aprovecharColaVacia(inicio)
	limite := time.Now().Add(time.Second)
	for {
		a.mu.Lock()
		preparada := a.candidato != nil
		a.mu.Unlock()
		if preparada {
			break
		}
		if time.Now().After(limite) {
			t.Fatal("no se preparó la descarga")
		}
		time.Sleep(time.Millisecond)
	}

	if a.aprovecharColaVacia(time.Now()) {
		t.Fatal("la confirmación previa no habilita el traspaso")
	}
	a.avisar("", time.Now())
	if a.aprovecharColaVacia(time.Now()) {
		t.Fatal("un heartbeat sin señal no habilita el traspaso")
	}
	a.avisar("deploy", time.Now())
	if !a.aprovecharColaVacia(time.Now()) || preparaciones != 1 {
		t.Fatalf("la señal confirmada debía reaprovechar un candidato, descargas=%d", preparaciones)
	}
}
