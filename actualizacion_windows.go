package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

const (
	modoHelperActualizacion = "--cc-print-update-helper"
	modoRecuperarTraspaso   = "--cc-print-update-recover"
	modoArranqueActualizado = "--cc-print-update-ready"
	prefijoPreparacion      = ".cc-print-update-"
	helperActualizacion     = "helper.exe"
	nuevoActualizacion      = "nuevo.exe"
	marcaHelperDisponible   = "helper-ready"
	marcaAgenteDisponible   = "agent-ready"
	sufijoBinarioAnterior   = ".anterior"
	sufijoMarcadorTraspaso  = ".actualizando"
)

var (
	procOpenUpdateMutex = kernel32.NewProc("OpenMutexW")
	procMoveFileExW     = kernel32.NewProc("MoveFileExW")
	errCandidatoActivo  = errors.New("el proceso candidato sigue activo")
)

// crearActualizadorWindows habilita descargas sólo desde una instalación versionada.
func crearActualizadorWindows(ctx context.Context) *coordinadorActualizacion {
	if _, ok := versionNumerica(versionAgente); !ok || !EstoyCorriendoDesdeLaInstalacion() {
		return nil
	}

	consumida, _ := leerEstadoActualizacion("actualizacion-consumida")
	if !esFirmaSHA256(consumida) {
		consumida = ""
	}
	a := nuevoCoordinadorActualizacion(ctx, consumida, prepararActualizacionWindows,
		lanzarHelperActualizacion, guardarSenalConsumida, jitterDeActualizacion)
	if anterior, err := leerEstadoActualizacion("actualizacion-reintento"); err == nil {
		if epoch, err := strconv.ParseInt(anterior, 10, 64); err == nil {
			if espera := time.Until(time.Unix(epoch, 0)); espera > 0 && espera <= time.Hour {
				a.proxima = time.Unix(epoch, 0)
			}
		}
	}
	go limpiarPreparacionesVencidas()
	return a
}

// jitterDeActualizacion distribuye los arranques y reintentos de equipos de una misma caja.
func jitterDeActualizacion() time.Duration {
	return time.Duration(rand.Intn(45000)) * time.Millisecond
}

// prepararActualizacionWindows descarga el activo y deja listo un helper de la versión instalada.
func prepararActualizacionWindows(ctx context.Context) (*candidatoActualizacion, error) {
	cliente := clienteParaActualizaciones()
	activo, err := buscarActivoDeActualizacion(ctx, cliente, versionAgente)
	if err != nil || activo == nil {
		return nil, err
	}
	instalado, err := RutaInstalada()
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(filepath.Dir(instalado), prefijoPreparacion)
	if err != nil {
		return nil, err
	}
	candidato := &candidatoActualizacion{Directorio: dir, Activo: *activo}
	if err := descargarActivoDeActualizacion(ctx, cliente, *activo, filepath.Join(dir, nuevoActualizacion)); err != nil {
		descartarCandidatoActualizacion(candidato)
		return nil, err
	}
	if err := copiarArchivoNuevo(instalado, filepath.Join(dir, helperActualizacion)); err != nil {
		descartarCandidatoActualizacion(candidato)
		return nil, err
	}
	return candidato, nil
}

// copiarArchivoNuevo crea exclusivamente una copia completa sin pisar ningún destino.
func copiarArchivoNuevo(origen, destino string) error {
	entrada, err := os.Open(origen)
	if err != nil {
		return err
	}
	defer entrada.Close()
	salida, err := os.OpenFile(destino, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	if _, err = io.Copy(salida, entrada); err == nil {
		err = salida.Sync()
	}
	if cerrarErr := salida.Close(); err == nil {
		err = cerrarErr
	}
	if err != nil {
		os.Remove(destino)
	}
	return err
}

// nombreMutexActualizacion identifica un traspaso por perfil, incluso desde otra sesión Windows.
func nombreMutexActualizacion() (*uint16, error) {
	instalado, err := RutaInstalada()
	if err != nil {
		return nil, err
	}
	instalado, err = filepath.Abs(instalado)
	if err != nil {
		return nil, err
	}
	firma := sha256.Sum256([]byte(strings.ToLower(filepath.Clean(instalado))))
	return syscall.UTF16PtrFromString(`Global\ComercioCityPrintUpdate-` + hex.EncodeToString(firma[:16]))
}

// crearMutexActualizacion gana la exclusión antes de lanzar el helper.
func crearMutexActualizacion() (syscall.Handle, error) {
	nombre, err := nombreMutexActualizacion()
	if err != nil {
		return 0, err
	}
	handle, _, callErr := procCreateMutexW.Call(0, 0, uintptr(unsafe.Pointer(nombre)))
	if handle == 0 {
		return 0, callErr
	}
	if callErr == syscall.Errno(errorAlreadyExists) {
		syscall.CloseHandle(syscall.Handle(handle))
		return 0, errors.New("ya hay una actualización en curso")
	}
	return syscall.Handle(handle), nil
}

// abrirMutexActualizacion conserva la exclusión sin tomar propiedad de un mutex de otro proceso.
func abrirMutexActualizacion() (syscall.Handle, error) {
	nombre, err := nombreMutexActualizacion()
	if err != nil {
		return 0, err
	}
	handle, _, callErr := procOpenUpdateMutex.Call(syscall.SYNCHRONIZE, 0, uintptr(unsafe.Pointer(nombre)))
	if handle == 0 {
		return 0, callErr
	}
	return syscall.Handle(handle), nil
}

// actualizacionEnCurso impide que Inicio o el instalador manual se superpongan al traspaso.
func actualizacionEnCurso() bool {
	handle, err := abrirMutexActualizacion()
	if err != nil {
		return errors.Is(err, syscall.ERROR_ACCESS_DENIED)
	}
	syscall.CloseHandle(handle)
	return true
}

// comandoAgenteOculto evita abrir una segunda consola durante la actualización automática.
func comandoAgenteOculto(ruta string, argumentos ...string) *exec.Cmd {
	comando := exec.Command(ruta, argumentos...)
	comando.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
	return comando
}

// lanzarHelperActualizacion arranca el mismo binario instalado desde su copia temporal.
// Sólo libera el agente al comprobar que el helper obtuvo su propio handle de exclusión.
func lanzarHelperActualizacion(senal string, candidato *candidatoActualizacion) error {
	return lanzarHelperDeTraspaso(candidato.Directorio, modoHelperActualizacion, candidato.Activo.Tag,
		strconv.FormatInt(candidato.Activo.Size, 10), candidato.Activo.Digest, senal)
}

func lanzarHelperDeTraspaso(dir, modo string, datos ...string) error {
	mutex, err := crearMutexActualizacion()
	if err != nil {
		return err
	}
	defer syscall.CloseHandle(mutex)

	argumentos := append([]string{modo, strconv.Itoa(os.Getpid())}, datos...)
	comando := comandoAgenteOculto(filepath.Join(dir, helperActualizacion), argumentos...)
	if err := comando.Start(); err != nil {
		return err
	}
	if _, err := esperarMarcaActualizacion(comando, filepath.Join(dir, marcaHelperDisponible), 2*time.Second); err != nil {
		comando.Process.Kill()
		return err
	}
	return nil
}

// esperarMarcaActualizacion exige que el proceso señale disponibilidad o entrega un error acotado.
func esperarMarcaActualizacion(comando *exec.Cmd, marca string, plazo time.Duration) (<-chan struct{}, error) {
	terminado := make(chan struct{})
	go func() {
		comando.Wait()
		close(terminado)
	}()
	reloj := time.NewTimer(plazo)
	defer reloj.Stop()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()

	for {
		if _, err := os.Stat(marca); err == nil {
			return terminado, nil
		}
		select {
		case <-tick.C:
		case <-terminado:
			return terminado, errors.New("el proceso de actualización terminó sin confirmar disponibilidad")
		case <-reloj.C:
			if _, err := os.Stat(marca); err == nil {
				return terminado, nil
			}
			return terminado, errors.New("el proceso de actualización no confirmó disponibilidad a tiempo")
		}
	}
}

// esFirmaSHA256 comprueba los datos acotados que recibe el helper de un proceso local.
func esFirmaSHA256(s string) bool {
	if len(s) != sha256.Size*2 || s != strings.ToLower(s) {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// directorioDePreparacion admite únicamente un directorio temporal dentro de la instalación.
func directorioDePreparacion(nombre string) (string, error) {
	if !strings.HasPrefix(nombre, prefijoPreparacion) || filepath.Base(nombre) != nombre ||
		strings.ContainsAny(nombre, `:/\`) || nombre == prefijoPreparacion {
		return "", errors.New("directorio de actualización no válido")
	}
	instalado, err := RutaInstalada()
	if err != nil {
		return "", err
	}
	ruta := filepath.Join(filepath.Dir(instalado), nombre)
	info, err := os.Lstat(ruta)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("no existe una preparación de actualización válida")
	}
	return ruta, nil
}

// ejecutarHelperActualizacion corre fuera del agente principal y no abre una consola ni consulta la red.
func ejecutarHelperActualizacion(argumentos []string) error {
	if len(argumentos) != 5 || !esFirmaSHA256(argumentos[3]) || !esFirmaSHA256(argumentos[4]) {
		return errors.New("faltan los datos verificados de la actualización")
	}
	tamano, err := strconv.ParseInt(argumentos[2], 10, 64)
	if err != nil || tamano < 1 || tamano > maximoBytesActualizacion {
		return errors.New("tamaño de actualización no válido")
	}
	publicada, ok := versionNumerica(argumentos[1])
	local, localOK := versionNumerica(versionAgente)
	if !ok || !localOK || !versionPosterior(publicada, local) {
		return errors.New("el helper sólo aplica una versión posterior")
	}

	dir, err := validarUbicacionHelper()
	if err != nil {
		return err
	}
	mutex, err := abrirMutexActualizacion()
	if err != nil {
		return err
	}
	defer func() {
		if mutex != 0 {
			syscall.CloseHandle(mutex)
		}
	}()

	if err := esperarAgenteOriginal(argumentos[0], dir); err != nil {
		return err
	}

	instalado, err := RutaInstalada()
	if err != nil {
		return err
	}
	restaurarAgente := func(causa error) error {
		// Conservamos una pausa si la versión previa debe relanzarse y recibe la misma señal.
		guardarEstadoActualizacion("actualizacion-reintento", strconv.FormatInt(time.Now().Add(10*time.Minute+jitterDeActualizacion()).Unix(), 10))
		syscall.CloseHandle(mutex)
		mutex = 0
		if err := comandoAgenteOculto(instalado).Start(); err != nil {
			return errors.Join(causa, fmt.Errorf("no se pudo relanzar la versión anterior: %w", err))
		}
		return causa
	}
	nuevo := filepath.Join(dir, nuevoActualizacion)
	if err := comprobarBinarioActualizacion(nuevo, tamano, argumentos[3]); err != nil {
		return restaurarAgente(err)
	}
	if config, err := leerConfig(); err != nil || config == nil {
		return errors.New("la configuración del equipo dejó de estar disponible durante el traspaso")
	}
	carpetaInicio, err := carpetaDeInicio()
	if err != nil {
		return restaurarAgente(err)
	}
	enInicio := filepath.Join(carpetaInicio, nombreDelEjecutable)

	var agenteNuevo *exec.Cmd
	var candidatoTerminado <-chan struct{}
	if err := aplicarArchivosActualizacion(instalado, enInicio, nuevo, func() error {
		comando := comandoAgenteOculto(instalado, modoArranqueActualizado, filepath.Base(dir), argumentos[1], argumentos[4])
		if err := comando.Start(); err != nil {
			return err
		}
		agenteNuevo = comando
		terminado, err := esperarMarcaActualizacion(comando, filepath.Join(dir, marcaAgenteDisponible), 15*time.Second)
		candidatoTerminado = terminado
		if err != nil {
			if detenerErr := detenerCandidatoActualizacion(comando, terminado); detenerErr != nil {
				return errors.Join(err, errCandidatoActivo, detenerErr)
			}
			agenteNuevo = nil
		}
		return err
	}); err != nil {
		if agenteNuevo != nil {
			// El agente espera el fin del traspaso antes de reclamar cualquier ticket.
			if detenerErr := detenerCandidatoActualizacion(agenteNuevo, candidatoTerminado); detenerErr != nil {
				return errors.Join(err, detenerErr)
			}
		}
		if recuperarErr := recuperarActualizacionInterrumpida(instalado); recuperarErr != nil {
			return errors.Join(err, recuperarErr)
		}
		return restaurarAgente(err)
	}
	Log("agente actualizado a %s y disponible para imprimir", argumentos[1])
	return nil
}

func validarUbicacionHelper() (string, error) {
	helper, err := os.Executable()
	if err != nil || !strings.EqualFold(filepath.Base(helper), helperActualizacion) {
		return "", errors.New("el helper debe ejecutarse desde la preparación local")
	}
	dir, err := directorioDePreparacion(filepath.Base(filepath.Dir(helper)))
	if err != nil || !mismaRuta(filepath.Dir(helper), dir) {
		return "", errors.New("el helper no se encuentra dentro de la instalación")
	}
	return dir, nil
}

// El agente conserva su PID hasta la marca. Esperar con el handle evita reutilizarlo.
func esperarAgenteOriginal(pidOriginal, dir string) error {
	pid, err := strconv.ParseUint(pidOriginal, 10, 32)
	if err != nil || pid == 0 || uint32(pid) == uint32(os.Getpid()) {
		return errors.New("proceso original no válido")
	}
	padre, err := syscall.OpenProcess(syscall.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return err
	}
	defer syscall.CloseHandle(padre)
	if err := os.WriteFile(filepath.Join(dir, marcaHelperDisponible), nil, 0600); err != nil {
		return err
	}
	return esperarHandleDeActualizacion(padre)
}

// detenerCandidatoActualizacion espera que Windows libere el binario de una actualización fallida.
func detenerCandidatoActualizacion(comando *exec.Cmd, terminado <-chan struct{}) error {
	select {
	case <-terminado:
		return nil
	default:
	}
	err := comando.Process.Kill()
	select {
	case <-terminado:
		return nil
	case <-time.After(3 * time.Second):
		return errors.Join(errors.New("Windows todavía tiene abierto el ejecutable candidato"), err)
	}
}

// esperarHandleDeActualizacion espera a que Windows libere el ejecutable, con un plazo acotado.
func esperarHandleDeActualizacion(handle syscall.Handle) error {
	salida, err := syscall.WaitForSingleObject(handle, 15000)
	if err != nil {
		return err
	}
	if salida != syscall.WAIT_OBJECT_0 {
		return errors.New("Windows todavía tiene abierto el ejecutable original")
	}
	return nil
}

// comprobarBinarioActualizacion vuelve a comprobar tamaño y digest antes de instalar.
func comprobarBinarioActualizacion(ruta string, size int64, digest string) error {
	f, err := os.Open(ruta)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() != size {
		return errors.New("el archivo preparado cambió de tamaño o de tipo")
	}
	firma := sha256.New()
	n, err := io.Copy(firma, io.LimitReader(f, size+1))
	if err != nil || n != size || hex.EncodeToString(firma.Sum(nil)) != digest {
		return errors.New("el archivo preparado no coincide con SHA256")
	}
	return nil
}

// reemplazarArchivoWindows intercambia un archivo por otro sin borrar antes el destino.
func reemplazarArchivoWindows(origen, destino string) error {
	de, err := syscall.UTF16PtrFromString(origen)
	if err != nil {
		return err
	}
	hacia, err := syscall.UTF16PtrFromString(destino)
	if err != nil {
		return err
	}
	const reemplazarYConfirmar = 0x1 | 0x8 // MOVEFILE_REPLACE_EXISTING | MOVEFILE_WRITE_THROUGH.
	ret, _, err := procMoveFileExW.Call(uintptr(unsafe.Pointer(de)), uintptr(unsafe.Pointer(hacia)), reemplazarYConfirmar)
	if ret == 0 {
		return err
	}
	return nil
}

// copiaTemporalActualizacion escribe una copia completa en el mismo volumen del destino.
func copiaTemporalActualizacion(origen, destino string) (string, error) {
	archivo, err := os.CreateTemp(filepath.Dir(destino), ".cc-print-copia-*.tmp")
	if err != nil {
		return "", err
	}
	defer archivo.Close()
	nombre := archivo.Name()

	entrada, err := os.Open(origen)
	if err != nil {
		archivo.Close()
		os.Remove(nombre)
		return "", err
	}
	defer entrada.Close()

	if _, err = io.Copy(archivo, entrada); err == nil {
		err = archivo.Sync()
	}
	if cerrarErr := archivo.Close(); err == nil {
		err = cerrarErr
	}
	if err != nil {
		os.Remove(nombre)
		return "", err
	}
	return nombre, nil
}

// aplicarArchivosActualizacion retiene el Inicio anterior hasta que el agente nuevo está disponible.
func aplicarArchivosActualizacion(instalado, inicio, nuevo string, comprobarArranque func() error) error {
	marcador := instalado + sufijoMarcadorTraspaso
	if _, err := os.Lstat(marcador); err == nil {
		return errors.New("queda pendiente recuperar un traspaso anterior")
	} else if !os.IsNotExist(err) {
		return err
	}

	backupLocal, err := copiaTemporalActualizacion(instalado, instalado)
	if err != nil {
		return err
	}
	defer os.Remove(backupLocal)
	nuevoLocal, err := copiaTemporalActualizacion(nuevo, instalado)
	if err != nil {
		return err
	}
	defer os.Remove(nuevoLocal)

	// El archivo de Inicio original no se toca hasta la confirmación del heartbeat.
	var nuevoInicio string
	if _, err := os.Stat(inicio); err == nil {
		nuevoInicio, err = copiaTemporalActualizacion(nuevo, inicio)
		if err == nil {
			defer os.Remove(nuevoInicio)
		} else {
			Log("se mantuvo el lanzador previo en Inicio: %v", err)
		}
	} else if !os.IsNotExist(err) {
		Log("no se pudo consultar el lanzador previo en Inicio: %v", err)
	}

	anterior := instalado + sufijoBinarioAnterior
	if err := reemplazarArchivoWindows(backupLocal, anterior); err != nil {
		return err
	}
	if err := crearMarcadorTraspaso(marcador); err != nil {
		return err
	}
	if err := reemplazarArchivoWindows(nuevoLocal, instalado); err != nil {
		return errors.Join(err, os.Remove(marcador))
	}
	if err := comprobarArranque(); err != nil {
		if errors.Is(err, errCandidatoActivo) {
			return err
		}
		return errors.Join(err, recuperarActualizacionInterrumpida(instalado))
	}
	if err := os.Remove(marcador); err != nil {
		return err
	}
	if nuevoInicio != "" {
		if err := reemplazarArchivoWindows(nuevoInicio, inicio); err != nil {
			// El Inicio previo sigue delegando al ejecutable instalado y verificado.
			Log("se mantuvo el lanzador previo en Inicio: %v", err)
		}
	}
	return nil
}

// crearMarcadorTraspaso deja la recuperación pendiente en disco antes de tocar el ejecutable.
func crearMarcadorTraspaso(marcador string) error {
	archivo, err := os.OpenFile(marcador, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	if _, err = io.WriteString(archivo, "pendiente"); err == nil {
		err = archivo.Sync()
	}
	if cerrarErr := archivo.Close(); err == nil {
		err = cerrarErr
	}
	if err != nil {
		os.Remove(marcador)
	}
	return err
}

// recuperarActualizacionInterrumpida puede repetirse sin perder el último binario operativo.
func recuperarActualizacionInterrumpida(instalado string) error {
	marcador := instalado + sufijoMarcadorTraspaso
	if _, err := os.Stat(marcador); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	previo := instalado + sufijoBinarioAnterior
	restauracion, err := copiaTemporalActualizacion(previo, instalado)
	if err != nil {
		return err
	}
	defer os.Remove(restauracion)
	if err := reemplazarBinarioParaRecuperar(restauracion, instalado, reemplazarEjecutableRecuperado); err != nil {
		return err
	}
	return os.Remove(marcador)
}

// MoveFileEx puede dar acceso denegado si un proceso mantiene mapeado el destino.
// La sonda de apertura permite distinguir ese bloqueo de una falla real de permisos.
func reemplazarEjecutableRecuperado(origen, destino string) error {
	ruta, err := syscall.UTF16PtrFromString(destino)
	if err != nil {
		return err
	}
	const compartir = syscall.FILE_SHARE_READ | syscall.FILE_SHARE_WRITE | syscall.FILE_SHARE_DELETE
	handle, err := syscall.CreateFile(ruta, syscall.GENERIC_WRITE, compartir, nil, syscall.OPEN_EXISTING, 0, 0)
	if err == nil {
		syscall.CloseHandle(handle)
	} else if !os.IsNotExist(err) {
		return err
	}
	return reemplazarArchivoWindows(origen, destino)
}

// Da tiempo a que salga otro arranque que todavía tiene mapeado el ejecutable.
func reemplazarBinarioParaRecuperar(origen, destino string, reemplazar func(string, string) error) error {
	const (
		errorArchivoCompartido = syscall.Errno(32)
		errorArchivoBloqueado  = syscall.Errno(33)
	)
	hasta := time.Now().Add(1500 * time.Millisecond)
	for {
		err := reemplazar(origen, destino)
		if !errors.Is(err, errorArchivoCompartido) && !errors.Is(err, errorArchivoBloqueado) {
			return err
		}
		if time.Now().After(hasta) {
			return err
		}
		time.Sleep(75 * time.Millisecond)
	}
}

// Si se abre el canónico pendiente, el respaldo recupera el archivo una vez que Windows lo libera.
func delegarRecuperacionDesdeCanonico() bool {
	if !EstoyCorriendoDesdeLaInstalacion() {
		return false
	}
	instalado, err := RutaInstalada()
	if err != nil {
		return false
	}
	if _, err := os.Lstat(instalado + sufijoMarcadorTraspaso); os.IsNotExist(err) {
		return false
	} else if err != nil {
		Log("no se pudo consultar el traspaso de impresión: %v", err)
		return true
	}
	dir, err := os.MkdirTemp(filepath.Dir(instalado), prefijoPreparacion)
	if err == nil {
		err = copiarArchivoNuevo(instalado+sufijoBinarioAnterior, filepath.Join(dir, helperActualizacion))
		if err == nil {
			err = lanzarHelperDeTraspaso(dir, modoRecuperarTraspaso)
		}
		if err != nil {
			os.RemoveAll(dir)
		}
	}
	if err != nil {
		Log("no se pudo preparar la recuperación desde la instalación: %v", err)
	}
	return true
}

func ejecutarHelperRecuperacion(argumentos []string) error {
	if len(argumentos) != 1 {
		return errors.New("falta el proceso que mantiene abierto el programa")
	}
	dir, err := validarUbicacionHelper()
	if err != nil {
		return err
	}
	mutex, err := abrirMutexActualizacion()
	if err != nil {
		return err
	}
	defer func() {
		if mutex != 0 {
			syscall.CloseHandle(mutex)
		}
	}()
	if err := esperarAgenteOriginal(argumentos[0], dir); err != nil {
		return err
	}
	instalado, err := RutaInstalada()
	if err != nil {
		return err
	}
	if err := recuperarActualizacionInterrumpida(instalado); err != nil {
		return err
	}

	syscall.CloseHandle(mutex)
	mutex = 0
	return comandoAgenteOculto(instalado).Start()
}

// leerEstadoActualizacion lee sólo el marcador local acotado, fuera de config.json.
func leerEstadoActualizacion(nombre string) (string, error) {
	carpeta, err := carpetaDeDatos()
	if err != nil {
		return "", err
	}
	f, err := os.Open(filepath.Join(carpeta, nombre))
	if err != nil {
		return "", err
	}
	defer f.Close()
	valor, err := io.ReadAll(io.LimitReader(f, 65))
	return string(valor), err
}

// guardarEstadoActualizacion reemplaza un marcador sin dejar contenido parcial.
func guardarEstadoActualizacion(nombre, valor string) error {
	carpeta, err := carpetaDeDatos()
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(carpeta, ".cc-print-senal-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = io.WriteString(f, valor); err == nil {
		err = f.Sync()
	}
	if cerrarErr := f.Close(); err == nil {
		err = cerrarErr
	}
	if err != nil {
		return err
	}
	return reemplazarArchivoWindows(f.Name(), filepath.Join(carpeta, nombre))
}

// guardarSenalConsumida conserva sólo el SHA256 de la señal, no el valor ni datos del negocio.
func guardarSenalConsumida(senal string) error {
	return guardarEstadoActualizacion("actualizacion-consumida", senal)
}

// confirmarArranqueActualizado se llama con configuración y mutex del agente ya confirmados.
func confirmarArranqueActualizado(config *Config, argumentos []string) error {
	if len(argumentos) != 3 || argumentos[1] != versionAgente || !esFirmaSHA256(argumentos[2]) || !actualizacionEnCurso() {
		return errors.New("el arranque de actualización no coincide con el traspaso")
	}
	dir, err := directorioDePreparacion(argumentos[0])
	if err != nil {
		return err
	}
	impresoras, err := ListarImpresoras()
	if err != nil {
		return err
	}
	ctx, cancelar := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancelar()
	if _, err := pedirHeartbeat(ctx, config, impresoras, true); err != nil {
		// Un 401 en modo de prueba no borra los datos de vínculo de la versión anterior.
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, marcaAgenteDisponible), nil, 0600); err != nil {
		return err
	}
	instalado, err := RutaInstalada()
	if err != nil {
		return err
	}
	// La validación no reclama tickets. El helper retira el marcador al confirmar el swap.
	hasta := time.Now().Add(20 * time.Second)
	for {
		_, err := os.Stat(instalado + sufijoMarcadorTraspaso)
		if os.IsNotExist(err) {
			break
		}
		if err != nil || time.Now().After(hasta) {
			return errors.New("el traspaso no finalizó")
		}
		time.Sleep(25 * time.Millisecond)
	}
	if err := guardarSenalConsumida(argumentos[2]); err != nil {
		Log("agente actualizado, no se pudo conservar la señal: %v", err)
	}
	go limpiarPreparacionExitosa(dir)
	return nil
}

// limpiarPreparacionExitosa espera a que el helper deje de usar el ejecutable temporal.
func limpiarPreparacionExitosa(dir string) {
	for i := 0; i < 15; i++ {
		if !actualizacionEnCurso() {
			os.RemoveAll(dir)
			return
		}
		time.Sleep(time.Second)
	}
}

// delegarDesdeInicio arranca el instalado sin permitir que una copia de Inicio lo sobreescriba.
func delegarDesdeInicio() bool {
	origen, err := os.Executable()
	inicio, inicioErr := carpetaDeInicio()
	if err != nil || inicioErr != nil || !mismaRuta(origen, filepath.Join(inicio, nombreDelEjecutable)) {
		return false
	}
	if config, err := leerConfig(); err != nil || config == nil {
		Log("Inicio omitió el agente porque no tiene una configuración vinculada")
		return true
	}
	instalado, err := RutaInstalada()
	if err == nil {
		if _, marcaErr := os.Stat(instalado + sufijoMarcadorTraspaso); marcaErr == nil {
			mutex, mutexErr := crearMutexActualizacion()
			if mutexErr != nil {
				Log("Inicio encontró otra instancia recuperando la actualización")
				return true
			}
			err = recuperarActualizacionInterrumpida(instalado)
			syscall.CloseHandle(mutex)
		}
	}
	if err == nil {
		if _, statErr := os.Stat(instalado); os.IsNotExist(statErr) {
			instalado, err = InstalarEnElEquipo()
		}
	}
	if err == nil {
		err = comandoAgenteOculto(instalado).Start()
	}
	if err != nil {
		Log("Inicio no pudo abrir el agente instalado: %v", err)
	}
	return true
}

// limpiarPreparacionesVencidas retira temporales que quedaron bloqueados por el helper al salir.
func limpiarPreparacionesVencidas() {
	instalado, err := RutaInstalada()
	if err != nil {
		return
	}
	entradas, err := os.ReadDir(filepath.Dir(instalado))
	if err != nil {
		return
	}
	for _, entrada := range entradas {
		if !entrada.IsDir() || !strings.HasPrefix(entrada.Name(), prefijoPreparacion) {
			continue
		}
		info, err := entrada.Info()
		if err == nil && time.Since(info.ModTime()) > time.Hour {
			if dir, err := directorioDePreparacion(entrada.Name()); err == nil {
				os.RemoveAll(dir)
			}
		}
	}
}
