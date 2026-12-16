package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestMensajeDeError cubre lo que el operador lee cuando falla un pedido al servidor: el motivo que
// mando el sistema si lo mando, y un texto util cuando quien contesto no fue el sistema.
func TestMensajeDeError(t *testing.T) {
	casos := []struct {
		nombre   string
		cuerpo   string
		status   int
		esperado string
	}{
		{
			"el sistema explica el motivo en error",
			`{"error":"El codigo no es valido o ya se uso"}`,
			404,
			"El codigo no es valido o ya se uso",
		},
		{
			"el sistema explica el motivo en message",
			`{"message":"Too Many Attempts."}`,
			429,
			"Too Many Attempts.",
		},
		{
			"404 en HTML: lo contesto el hosting y no el sistema",
			`<!DOCTYPE html><html><head><title>404 Not Found</title></head><body>404</body></html>`,
			404,
			"no se encontro el servicio de impresion en esa direccion, avisa a soporte",
		},
		{
			"404 sin cuerpo",
			``,
			404,
			"no se encontro el servicio de impresion en esa direccion, avisa a soporte",
		},
		{
			"otro status sin JSON conserva el mensaje de siempre",
			`<html>Bad Gateway</html>`,
			502,
			"el servidor respondio 502",
		},
		{
			"JSON sin motivo conserva el mensaje de siempre",
			`{}`,
			404,
			"el servidor respondio 404",
		},
	}

	for _, caso := range casos {
		err := mensajeDeError([]byte(caso.cuerpo), caso.status)
		if err == nil || err.Error() != caso.esperado {
			t.Errorf("%s: se esperaba %q y se obtuvo %v", caso.nombre, caso.esperado, err)
		}
	}
}

func TestConfirmarHeartbeatRequiereHTTPOKYJSONOK(t *testing.T) {
	for _, caso := range []struct {
		nombre string
		status int
		cuerpo string
		valido bool
	}{
		{"autenticado", http.StatusOK, `{"ok":true}`, true},
		{"sin_contenido", http.StatusNoContent, "", false},
		{"negativo", http.StatusOK, `{"ok":false}`, false},
		{"sin_campo", http.StatusOK, `{}`, false},
		{"no_autorizado", http.StatusUnauthorized, `{"ok":true}`, false},
	} {
		t.Run(caso.nombre, func(t *testing.T) {
			w := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.Header.Get("X-Print-Agent-Token") != "token-vinculado" {
					t.Error("faltó autenticar el heartbeat")
				}
				w.WriteHeader(caso.status)
				w.Write([]byte(caso.cuerpo))
			}))
			defer w.Close()
			clienteAnterior := clienteHTTP
			clienteHTTP = w.Client()
			defer func() { clienteHTTP = clienteAnterior }()
			_, err := pedirHeartbeat(context.Background(), &Config{ApiURL: w.URL, Token: "token-vinculado"}, nil, true)
			if (err == nil) != caso.valido {
				t.Fatalf("confirmación válida=%v: %v", caso.valido, err)
			}
		})
	}
}

// TestMensajeDeErrorNoAutorizado confirma que el 401 sigue siendo el error terminal de siempre,
// con cualquier cuerpo.
func TestMensajeDeErrorNoAutorizado(t *testing.T) {
	if err := mensajeDeError([]byte(`<html>nope</html>`), 401); err != ErrNoAutorizado {
		t.Errorf("el 401 tendria que ser ErrNoAutorizado y fue %v", err)
	}
}

func TestHeartbeatSoloPublicaSeñalSiFueExitoso(t *testing.T) {
	versionAnterior := versionAgente
	versionAgente = "v1.2.9"
	t.Cleanup(func() { versionAgente = versionAnterior })
	for _, status := range []int{http.StatusOK, http.StatusUnauthorized, http.StatusBadGateway} {
		w := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.Method != "POST" || req.URL.Path != "/api/print-agent/heartbeat" {
				t.Errorf("request inesperado %s %s", req.Method, req.URL.Path)
			}
			if req.Header.Get("X-ComercioCity-Print-Agent") != "v1.2.9" || req.Header.Get("X-Print-Agent-Token") != "token-vinculado" || req.Header.Get("User-Agent") != "ComercioCityPrint/v1.2.9" {
				t.Error("faltó anunciar versión o conservar el token")
			}
			w.Header().Set("X-ComercioCity-Print-Update", "señal-opaca")
			w.WriteHeader(status)
		}))
		clienteAnterior := clienteHTTP
		clienteHTTP = w.Client()
		observada, err := enviarHeartbeat(&Config{ApiURL: w.URL, Token: "token-vinculado"}, []string{"Caja"})
		clienteHTTP = clienteAnterior
		w.Close()
		if status == http.StatusOK {
			if err != nil || observada != "señal-opaca" {
				t.Fatalf("heartbeat %d: señal=%q error=%v", status, observada, err)
			}
		} else if err == nil || observada != "" {
			t.Fatalf("heartbeat %d habilitó actualización: señal=%q error=%v", status, observada, err)
		}
	}
}
