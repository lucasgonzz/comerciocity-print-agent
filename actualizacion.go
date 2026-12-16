package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// versionAgente se fija con -ldflags en el workflow de releases.
// Una compilación local no participa en la autoactualización.
var versionAgente = "dev"

const (
	nombreActivoActualizacion      = "ComercioCityPrint.exe"
	repoDeActualizaciones          = "lucasgonzz/comerciocity-print-agent"
	ultimaReleaseURL               = "https://api.github.com/repos/" + repoDeActualizaciones + "/releases/latest"
	baseDeDescargaActualizacion    = "https://github.com/" + repoDeActualizaciones + "/releases/download/"
	maximoJSONActualizacion        = 256 << 10
	maximoBytesActualizacion       = 64 << 20
	headerSenalActualizacion       = "X-ComercioCity-Print-Update"
	headerVersionAgente            = "X-ComercioCity-Print-Agent"
	vigenciaSenalActualizacion     = 75 * time.Second
	esperaMinimaErrorActualizacion = time.Minute
	esperaMaximaErrorActualizacion = time.Hour
	maximaEsperaDeGitHub           = 24 * time.Hour
)

var patronVersionAgente = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

// activoActualizacion contiene únicamente los valores validados de la publicación oficial.
type activoActualizacion struct {
	URL, Digest, Tag string
	Size             int64
}

// versionNumerica acepta exactamente el esquema de tags de publicación estable.
func versionNumerica(valor string) ([3]uint64, bool) {
	var salida [3]uint64
	if len(valor) > 64 {
		return salida, false
	}
	partes := patronVersionAgente.FindStringSubmatch(valor)
	if partes == nil {
		return salida, false
	}
	for i := range salida {
		numero, err := strconv.ParseUint(partes[i+1], 10, 64)
		if err != nil {
			return salida, false
		}
		salida[i] = numero
	}
	return salida, true
}

// versionPosterior compara cada componente numérico sin admitir prereleases ni retrocesos.
func versionPosterior(publicada, local [3]uint64) bool {
	for i := range publicada {
		if publicada[i] != local[i] {
			return publicada[i] > local[i]
		}
	}
	return false
}

// clienteParaActualizaciones es independiente del cliente del comercio y no lleva su token.
func clienteParaActualizaciones() *http.Client {
	return &http.Client{Timeout: 35 * time.Second, CheckRedirect: validarRedirectDeActualizacion}
}

// validarRedirectDeActualizacion acepta sólo el CDN de GitHub para un activo del repositorio fijo.
// El endpoint de metadata no necesita redirecciones.
func validarRedirectDeActualizacion(req *http.Request, previas []*http.Request) error {
	if len(previas) == 0 || len(previas) >= 5 ||
		previas[0].URL.Scheme != "https" || previas[0].URL.Host != "github.com" ||
		!strings.HasPrefix(previas[0].URL.String(), baseDeDescargaActualizacion) ||
		req.URL.Scheme != "https" || req.URL.User != nil || req.URL.Fragment != "" {
		return errors.New("redirección de actualización no permitida")
	}
	switch req.URL.Host {
	case "release-assets.githubusercontent.com", "objects.githubusercontent.com", "github-releases.githubusercontent.com":
		return nil
	default:
		return errors.New("la descarga intentó salir del CDN oficial de GitHub")
	}
}

// limiteDeActualizacionGitHub conserva lo que GitHub pidió esperar, sin guardar la respuesta.
type limiteDeActualizacionGitHub struct {
	status int
	espera time.Duration
}

func (limite *limiteDeActualizacionGitHub) Error() string {
	return fmt.Sprintf("GitHub limitó las consultas de actualización (HTTP %d)", limite.status)
}

// esperaPorLimiteGitHub lee Retry-After o el tiempo de reactivación que indica GitHub.
func esperaPorLimiteGitHub(res *http.Response, ahora time.Time) time.Duration {
	if res.StatusCode != http.StatusForbidden && res.StatusCode != http.StatusTooManyRequests {
		return 0
	}
	retry := res.Header.Get("Retry-After")
	if segundos, err := strconv.ParseUint(retry, 10, 32); err == nil && segundos > 0 {
		return acotarEsperaGitHub(time.Duration(segundos) * time.Second)
	}
	if fecha, err := http.ParseTime(retry); err == nil && fecha.After(ahora) {
		return acotarEsperaGitHub(fecha.Sub(ahora))
	}
	if epoch, err := strconv.ParseInt(res.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
		if demora := time.Unix(epoch, 0).Sub(ahora); demora > 0 {
			return acotarEsperaGitHub(demora)
		}
	}
	return esperaMinimaErrorActualizacion
}

// acotarEsperaGitHub protege el plazo ante una fecha inválida o demasiado distante.
func acotarEsperaGitHub(demora time.Duration) time.Duration {
	if demora > maximaEsperaDeGitHub {
		return maximaEsperaDeGitHub
	}
	return demora
}

// errorDeRespuestaGitHub normaliza fallas sin registrar URLs de descarga firmadas.
func errorDeRespuestaGitHub(res *http.Response) error {
	if espera := esperaPorLimiteGitHub(res, time.Now()); espera != 0 {
		return &limiteDeActualizacionGitHub{status: res.StatusCode, espera: espera}
	}
	return fmt.Errorf("GitHub respondió HTTP %d a la actualización", res.StatusCode)
}

// buscarActivoDeActualizacion comprueba el tag, versión local y manifiesto de la release estable.
// Devuelve nil sin error si la versión oficial no es posterior.
func buscarActivoDeActualizacion(ctx context.Context, cliente *http.Client, versionLocal string) (*activoActualizacion, error) {
	local, ok := versionNumerica(versionLocal)
	if !ok {
		return nil, errors.New("la compilación local no tiene versión de release")
	}
	req, err := http.NewRequestWithContext(ctx, "GET", ultimaReleaseURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "ComercioCityPrint/"+versionLocal)

	res, err := cliente.Do(req)
	if err != nil {
		return nil, errors.New("no se pudo consultar la última versión oficial")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, errorDeRespuestaGitHub(res)
	}
	metadata, err := io.ReadAll(io.LimitReader(res.Body, maximoJSONActualizacion+1))
	if err != nil || len(metadata) > maximoJSONActualizacion {
		return nil, errors.New("los datos de la publicación superan el límite de lectura")
	}

	var release struct {
		Tag        string `json:"tag_name"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
		Assets     []struct {
			Name   string `json:"name"`
			State  string `json:"state"`
			Size   int64  `json:"size"`
			Digest string `json:"digest"`
			URL    string `json:"browser_download_url"`
		} `json:"assets"`
	}
	if json.Unmarshal(metadata, &release) != nil || release.Draft || release.Prerelease {
		return nil, errors.New("la publicación devuelta por GitHub no es estable")
	}
	publicada, ok := versionNumerica(release.Tag)
	if !ok {
		return nil, errors.New("el tag oficial no tiene el formato esperado")
	}
	if !versionPosterior(publicada, local) {
		return nil, nil
	}

	for _, asset := range release.Assets {
		if asset.Name != nombreActivoActualizacion {
			continue
		}
		digest := strings.TrimPrefix(asset.Digest, "sha256:")
		decodificado, err := hex.DecodeString(digest)
		if asset.State != "uploaded" || asset.Size < 1 || asset.Size > maximoBytesActualizacion ||
			digest == asset.Digest || err != nil || len(decodificado) != sha256.Size ||
			asset.URL != baseDeDescargaActualizacion+release.Tag+"/"+nombreActivoActualizacion {
			return nil, errors.New("el binario oficial no tiene HTTPS, tamaño o SHA256 verificables")
		}
		return &activoActualizacion{URL: asset.URL, Digest: strings.ToLower(digest), Tag: release.Tag, Size: asset.Size}, nil
	}
	return nil, errors.New("la última publicación no contiene el ejecutable")
}

// descargarActivoDeActualizacion verifica el archivo completo antes de dejarlo disponible.
// Un activo incompleto o distinto del manifiesto nunca se entrega al helper.
func descargarActivoDeActualizacion(ctx context.Context, cliente *http.Client, activo activoActualizacion, destino string) error {
	if _, ok := versionNumerica(activo.Tag); !ok ||
		activo.URL != baseDeDescargaActualizacion+activo.Tag+"/"+nombreActivoActualizacion ||
		activo.Size < 1 || activo.Size > maximoBytesActualizacion {
		return errors.New("la URL o el tamaño del ejecutable no son válidos")
	}
	req, err := http.NewRequestWithContext(ctx, "GET", activo.URL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/octet-stream")
	req.Header.Set("User-Agent", "ComercioCityPrint")
	res, err := cliente.Do(req)
	if err != nil {
		return errors.New("no se pudo descargar el ejecutable oficial")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return errorDeRespuestaGitHub(res)
	}
	if res.ContentLength > 0 && res.ContentLength != activo.Size {
		return errors.New("el tamaño HTTP no coincide con el manifiesto de GitHub")
	}

	archivo, err := os.OpenFile(destino, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	conservar := false
	defer func() {
		archivo.Close()
		if !conservar {
			os.Remove(destino)
		}
	}()
	firma := sha256.New()
	escritos, err := io.Copy(io.MultiWriter(archivo, firma), io.LimitReader(res.Body, activo.Size+1))
	if err != nil || escritos != activo.Size || hex.EncodeToString(firma.Sum(nil)) != activo.Digest {
		return errors.New("el ejecutable descargado no coincide con el tamaño y SHA256 publicados")
	}
	if err := archivo.Sync(); err != nil {
		return err
	}
	if err := archivo.Close(); err != nil {
		return err
	}
	conservar = true
	return nil
}

// firmaDeSeñal limita el dato opaco y evita exponerlo en logs, nombres de archivo o comandos.
func firmaDeSeñal(valor string) string {
	if len(valor) == 0 || len(valor) > 256 || strings.TrimSpace(valor) == "" {
		return ""
	}
	firma := sha256.Sum256([]byte(valor))
	return hex.EncodeToString(firma[:])
}

// candidatoActualizacion contiene el binario y helper ya preparados para Windows.
type candidatoActualizacion struct {
	Directorio string
	Activo     activoActualizacion
}

// coordinadorActualizacion conecta el heartbeat con el sondeo vacío sin descargar en el sondeo.
type coordinadorActualizacion struct {
	mu        sync.Mutex
	ctx       context.Context
	preparar  func(context.Context) (*candidatoActualizacion, error)
	lanzar    func(string, *candidatoActualizacion) error
	persistir func(string) error
	jitter    func() time.Duration

	senal, consumida string
	confirmada       time.Time
	preparadaEn      time.Time
	proxima          time.Time
	errores          int
	preparando       bool
	candidato        *candidatoActualizacion
}

// nuevoCoordinadorActualizacion configura el flujo para un único proceso del agente.
func nuevoCoordinadorActualizacion(
	ctx context.Context, consumida string,
	preparar func(context.Context) (*candidatoActualizacion, error),
	lanzar func(string, *candidatoActualizacion) error,
	persistir func(string) error,
	jitter func() time.Duration,
) *coordinadorActualizacion {
	return &coordinadorActualizacion{
		ctx: ctx, preparar: preparar, lanzar: lanzar, persistir: persistir, jitter: jitter,
		consumida: consumida,
	}
}

// avisar registra sólo un heartbeat exitoso. Un valor vacío revoca la elegibilidad en memoria.
func (a *coordinadorActualizacion) avisar(valor string, ahora time.Time) {
	senal := firmaDeSeñal(valor)
	a.mu.Lock()
	defer a.mu.Unlock()
	if senal == "" {
		// Un heartbeat sin señal retira el permiso, pero permite reutilizar la descarga.
		a.confirmada = time.Time{}
		return
	}
	a.confirmada = ahora
	if a.senal == senal {
		return
	}
	a.senal = senal
	if a.candidato != nil {
		go descartarCandidatoActualizacion(a.candidato)
		a.candidato = nil
	}
	if demora := ahora.Add(a.jitter()); demora.After(a.proxima) {
		a.proxima = demora
	}
}

// aprovecharColaVacia prepara en segundo plano y sólo pide salir si Windows tomó el traspaso.
// Se llama después de un sondeo exitoso sin tickets, nunca desde el heartbeat.
func (a *coordinadorActualizacion) aprovecharColaVacia(ahora time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ctx.Err() != nil || a.senal == "" || a.senal == a.consumida || a.confirmada.IsZero() ||
		ahora.Sub(a.confirmada) > vigenciaSenalActualizacion || ahora.Before(a.proxima) {
		return false
	}

	if a.candidato != nil {
		if !a.confirmada.After(a.preparadaEn) {
			return false
		}
		if err := a.lanzar(a.senal, a.candidato); err != nil {
			a.posponer(err, ahora)
			// El helper puede haber iniciado. Un candidato nuevo usa otro directorio.
			go descartarCandidatoActualizacion(a.candidato)
			a.candidato = nil
			return false
		}
		a.candidato = nil // Desde aquí el helper posee la preparación.
		return true
	}

	if !a.preparando {
		a.preparando = true
		go a.prepararCandidato(a.senal)
	}
	return false
}

// prepararCandidato hace I/O fuera del sondeo y descarta respuestas de señales ya revocadas.
func (a *coordinadorActualizacion) prepararCandidato(senal string) {
	candidato, err := a.preparar(a.ctx)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.preparando = false
	if a.ctx.Err() != nil || a.senal != senal {
		go descartarCandidatoActualizacion(candidato)
		return
	}
	if err != nil {
		a.posponer(err, time.Now())
		return
	}
	if candidato != nil {
		a.candidato = candidato
		a.preparadaEn = time.Now()
		return
	}
	if a.confirmada.IsZero() {
		return
	}

	if err := a.persistir(senal); err != nil {
		a.posponer(err, time.Now())
		return
	}
	a.consumida = senal
	a.errores = 0
}

// posponer aplica backoff exponencial con jitter y respeta el límite temporal de GitHub.
func (a *coordinadorActualizacion) posponer(err error, ahora time.Time) {
	a.errores++
	exponente := a.errores - 1
	if exponente > 6 {
		exponente = 6
	}
	demora := esperaMinimaErrorActualizacion << exponente
	if demora > esperaMaximaErrorActualizacion {
		demora = esperaMaximaErrorActualizacion
	}
	var limitado *limiteDeActualizacionGitHub
	if errors.As(err, &limitado) && limitado.espera > demora {
		demora = limitado.espera
	}
	a.proxima = ahora.Add(demora + a.jitter())
	Log("actualización diferida: %v", err)
}

// descartarCandidatoActualizacion borra sólo un directorio temporal creado por la preparación.
func descartarCandidatoActualizacion(candidato *candidatoActualizacion) {
	if candidato != nil && candidato.Directorio != "" {
		os.RemoveAll(candidato.Directorio)
	}
}
