// Rifa navideña SAO6: asigna un número de 3 dígitos a cada empleado del Excel
// y (solo con -enviar) le manda el correo con su número y la imagen.
//
//	go run .                        genera/lee asignaciones.csv y muestra el resumen. NO envía nada.
//	go run . -prueba yo@sao6.com.co -limite 6 -lote 2 -espera 1m
//	                                modo prueba: el mismo proceso, pero todos los correos van a esa
//	                                dirección y el registro queda en envios_prueba.db.
//	go run . -enviar                envía a los que falten, en lotes de 20 con 10 minutos de espera.
//
// A quién ya se le envió queda en envios.db (SQLite); si el script se detiene,
// al volver a ejecutarlo solo envía a los que faltan.
//
// Para enviar se necesitan SMTP_HOST, SMTP_PUERTO, SMTP_USER y SMTP_PASS en el archivo .env.
package main

import (
	"bytes"
	"crypto/tls"
	"database/sql"
	"encoding/base64"
	"encoding/csv"
	"errors"
	"flag"
	"fmt"
	"html"
	"log"
	"math/rand/v2"
	"mime"
	"mime/multipart"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"os"
	"strings"
	"time"

	"github.com/xuri/excelize/v2"
	_ "modernc.org/sqlite"
)

const (
	archivoExcel  = "GenConsultaMaestroGrid101 sin incapacitados.xlsx"
	archivoImagen = "Imagen.jpeg"
	archivoCSV    = "asignaciones.csv"
	asunto       = "🎄🏍️ ¡Ya tienes tu número para la rifa de la moto! | SAO6"
	bom           = "\xEF\xBB\xBF" // para que Excel abra el CSV con tildes y ñ
)

const cuerpo = `<div style="font-family:Arial,sans-serif;font-size:15px;color:#222;max-width:600px">
<p>Hola, <b>%s</b>:</p>
<p>¡Esta Navidad tenemos un regalo sobre ruedas y tú estás participando! En SAO6 queremos agradecerte por tu compromiso y dedicación durante este año, y por eso ya tienes un número para la gran rifa navideña de una moto Honda CB 125F.</p>
<p style="font-size:22px"><b>🎟️ TU NÚMERO ES: %s</b></p>
<p><b>¿Cuándo es el sorteo?</b><br>El jueves 24 de diciembre de 2026, con la Lotería de Bogotá, a las 11:15 p. m.</p>
<p><b>¿Cómo se gana?</b><br>Gana quien tenga el número que coincida, en el mismo orden, con los tres últimos dígitos del premio mayor.</p>
<img src="cid:imagen" alt="Rifa navideña SAO6" style="max-width:100%%">
</div>`

// Solo participa quien ingresó en esta fecha o antes: un año cumplido al 24/12/2026, día del sorteo.
var corteIngreso = time.Date(2025, 12, 24, 0, 0, 0, 0, time.UTC)

type persona struct{ nombre, correo, numero string }

const (
	archivoDB       = "envios.db"
	archivoDBPrueba = "envios_prueba.db" // el modo -prueba nunca toca la base real
)

func main() {
	enviar := flag.Bool("enviar", false, "envía los correos a todos los que falten")
	prueba := flag.String("prueba", "", "modo prueba: mismo proceso, pero TODOS los correos van a esta dirección")
	limite := flag.Int("limite", 0, "usar solo las primeras N personas (0 = todas)")
	tamLote := flag.Int("lote", 20, "correos por lote")
	esperaLote := flag.Duration("espera", 10*time.Minute, "espera entre lotes")
	flag.Parse()
	if *enviar && *prueba != "" {
		log.Fatal("usa -enviar o -prueba, no los dos")
	}
	if *tamLote < 1 {
		log.Fatal("-lote debe ser 1 o más")
	}

	personas, err := cargar()
	if err != nil {
		log.Fatal(err)
	}
	if *limite > 0 && *limite < len(personas) {
		personas = personas[:*limite]
	}
	archivoDB := archivoDB
	if *prueba != "" {
		archivoDB = archivoDBPrueba
	}
	db, err := abrirDB(archivoDB)
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()
	faltan, err := pendientes(db, personas)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("%d personas, %d pendientes de envío según %s.\n", len(personas), len(faltan), archivoDB)

	if !*enviar && *prueba == "" {
		fmt.Println("No se envió nada. Usa -prueba <correo> para probar o -enviar para el envío real.")
		return
	}
	if *prueba != "" {
		fmt.Printf("MODO PRUEBA: todos los correos van a %s, nadie más recibe nada.\n", *prueba)
	}

	if len(faltan) == 0 {
		fmt.Println("No hay nadie pendiente; no se envía nada.")
		return
	}

	imagen, err := os.ReadFile(archivoImagen)
	if err != nil {
		log.Fatal(err)
	}

	// Si el script se reinició, respeta la espera contando desde el último envío registrado.
	var ultimo sql.NullString
	if err := db.QueryRow(`SELECT MAX(fecha) FROM enviados`).Scan(&ultimo); err != nil {
		log.Fatal(err)
	}
	if t, err := time.Parse(time.RFC3339, ultimo.String); err == nil {
		if falta := *esperaLote - time.Since(t); falta > 0 {
			fmt.Printf("El último envío fue hace poco; esperando %v antes de continuar...\n", falta.Round(time.Second))
			time.Sleep(falta)
		}
	}

	for i := 0; i < len(faltan); i += *tamLote {
		if i > 0 {
			fmt.Printf("Lote enviado, faltan %d. Esperando %v...\n", len(faltan)-i, *esperaLote)
			time.Sleep(*esperaLote)
		}
		// Conexión nueva por lote: la anterior no sobrevive a la espera.
		c, err := conectar()
		if err != nil {
			log.Fatal(err)
		}
		for _, p := range faltan[i:min(i+*tamLote, len(faltan))] {
			destino := p.correo
			if *prueba != "" {
				destino = *prueba
			}
			if err := enviarCorreo(c, destino, mensaje(p, destino, imagen)); err != nil {
				// Se detiene al primer error; al volver a ejecutar continúa donde quedó.
				log.Fatalf("falló el envío a %s: %v", destino, err)
			}
			// Se registra tras cada envío para que nadie reciba el correo dos veces.
			if _, err := db.Exec(`INSERT INTO enviados (correo, numero, fecha) VALUES (?, ?, ?)`,
				p.correo, p.numero, time.Now().Format(time.RFC3339)); err != nil {
				log.Fatalf("enviado a %s pero no se pudo registrar en %s: %v", p.correo, archivoDB, err)
			}
			fmt.Printf("✔ %s %s -> %s\n", p.numero, p.nombre, destino)
		}
		c.Quit()
	}
	fmt.Println("Envío terminado.")
}

// abrirDB abre (o crea) la base SQLite donde queda a quién ya se le envió.
func abrirDB(ruta string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", ruta)
	if err != nil {
		return nil, err
	}
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS enviados (correo TEXT PRIMARY KEY, numero TEXT NOT NULL, fecha TEXT NOT NULL)`)
	return db, err
}

// pendientes devuelve las personas cuyo correo aún no está en la tabla enviados.
func pendientes(db *sql.DB, personas []persona) ([]persona, error) {
	filas, err := db.Query(`SELECT correo FROM enviados`)
	if err != nil {
		return nil, err
	}
	defer filas.Close()
	enviados := map[string]bool{}
	for filas.Next() {
		var correo string
		if err := filas.Scan(&correo); err != nil {
			return nil, err
		}
		enviados[correo] = true
	}
	var faltan []persona
	for _, p := range personas {
		if !enviados[p.correo] {
			faltan = append(faltan, p)
		}
	}
	return faltan, filas.Err()
}

// cargar devuelve las asignaciones del CSV; si no existe, las crea desde el Excel.
// shortcut: una vez creado el CSV el Excel no se vuelve a leer; si entra gente
// nueva hay que agregarla a mano al CSV (borrarlo cambiaría todos los números).
func cargar() ([]persona, error) {
	datos, err := os.ReadFile(archivoCSV)
	if errors.Is(err, os.ErrNotExist) {
		personas, err := leerExcel()
		if err != nil {
			return nil, err
		}
		numeros, err := asignar(len(personas))
		if err != nil {
			return nil, err
		}
		for i := range personas {
			personas[i].numero = numeros[i]
		}
		return personas, guardar(personas)
	}
	if err != nil {
		return nil, err
	}
	r := csv.NewReader(strings.NewReader(strings.TrimPrefix(string(datos), bom)))
	r.Comma = ';'
	filas, err := r.ReadAll()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", archivoCSV, err)
	}
	var personas []persona
	for _, f := range filas[1:] {
		personas = append(personas, persona{f[0], f[1], f[2]})
	}
	return personas, nil
}

func guardar(personas []persona) error {
	var b bytes.Buffer
	b.WriteString(bom)
	w := csv.NewWriter(&b)
	w.Comma = ';' // separador que espera Excel en español
	w.Write([]string{"nombre", "correo", "numero"})
	for _, p := range personas {
		w.Write([]string{p.nombre, p.correo, p.numero})
	}
	w.Flush()
	return os.WriteFile(archivoCSV, b.Bytes(), 0o644)
}

func leerExcel() ([]persona, error) {
	f, err := excelize.OpenFile(archivoExcel)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	filas, err := f.GetRows(f.GetSheetName(0))
	if err != nil {
		return nil, err
	}
	if len(filas) == 0 {
		return nil, errors.New("el Excel está vacío")
	}
	colNombre, colCorreo, colIngreso := -1, -1, -1
	for i, t := range filas[0] {
		switch strings.ToLower(strings.TrimSpace(t)) {
		case "nombre del empleado":
			colNombre = i
		case "correo":
			colCorreo = i
		case "fecha ingreso":
			colIngreso = i
		}
	}
	if colNombre < 0 || colCorreo < 0 || colIngreso < 0 {
		return nil, errors.New(`el Excel no tiene las columnas "Nombre del empleado", "Fecha ingreso" y "Correo"`)
	}
	celda := func(fila []string, i int) string {
		if i >= len(fila) {
			return ""
		}
		return strings.TrimSpace(fila[i])
	}
	var personas []persona
	vistos := map[string]bool{}
	sinAnio := 0
	defer func() {
		fmt.Printf("%d personas excluidas por ingresar después del %s (no cumplen el año).\n", sinAnio, corteIngreso.Format("02/01/2006"))
	}()
	for n, fila := range filas[1:] {
		nombre := celda(fila, colNombre)
		if nombre == "" {
			continue // fila vacía
		}
		ingreso, err := time.Parse("2006-01-02", celda(fila, colIngreso))
		if err != nil {
			fmt.Printf("OMITIDO fila %d: %s — fecha de ingreso inválida %q\n", n+2, nombre, celda(fila, colIngreso))
			continue
		}
		if ingreso.After(corteIngreso) {
			sinAnio++
			continue
		}
		correo := strings.ToLower(celda(fila, colCorreo))
		if a, err := mail.ParseAddress(correo); err != nil || a.Address != correo {
			fmt.Printf("OMITIDO fila %d: %s — correo inválido %q\n", n+2, nombre, correo)
			continue
		}
		if vistos[correo] {
			fmt.Printf("OMITIDO fila %d: %s — correo repetido %s\n", n+2, nombre, correo)
			continue
		}
		vistos[correo] = true
		personas = append(personas, persona{nombre: nombre, correo: correo})
	}
	return personas, nil
}

// asignar devuelve n números distintos al azar entre 000 y 999.
func asignar(n int) ([]string, error) {
	if n > 1000 {
		return nil, fmt.Errorf("hay %d personas y solo 1000 números: no alcanza para que sean únicos", n)
	}
	numeros := make([]string, n)
	for i, v := range rand.Perm(1000)[:n] {
		numeros[i] = fmt.Sprintf("%03d", v)
	}
	return numeros, nil
}

var remitente string // SMTP_USER

func conectar() (*smtp.Client, error) {
	// Lee .env (líneas CLAVE=valor, el valor se toma tal cual, sin comillas).
	datos, _ := os.ReadFile(".env")
	for _, l := range strings.Split(string(datos), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(l), "="); ok && !strings.HasPrefix(k, "#") {
			os.Setenv(k, v)
		}
	}
	host, pass := os.Getenv("SMTP_HOST"), os.Getenv("SMTP_PASS")
	remitente = os.Getenv("SMTP_USER")
	puerto := os.Getenv("SMTP_PUERTO")
	if host == "" || puerto == "" || pass == "" || remitente == "" {
		return nil, errors.New("faltan SMTP_HOST, SMTP_PUERTO, SMTP_USER o SMTP_PASS en el archivo .env")
	}
	// shortcut: STARTTLS + AUTH PLAIN fijos (lo normal en 587); cambiar aquí si el servidor pide otra cosa.
	c, err := smtp.Dial(host + ":" + puerto)
	if err != nil {
		return nil, err
	}
	if err := c.StartTLS(&tls.Config{ServerName: host}); err != nil {
		return nil, err
	}
	return c, c.Auth(smtp.PlainAuth("", remitente, pass, host))
}

func enviarCorreo(c *smtp.Client, destino string, msg []byte) error {
	if err := c.Mail(remitente); err != nil {
		return err
	}
	if err := c.Rcpt(destino); err != nil {
		c.Reset()
		return err
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write(msg); err != nil {
		return err
	}
	return w.Close()
}

// mensaje arma el correo: HTML con la imagen incrustada debajo del texto.
func mensaje(p persona, destino string, imagen []byte) []byte {
	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	de := mail.Address{Name: "Recursos Humanos SAO6", Address: remitente}
	fmt.Fprintf(&b, "From: %s\r\nTo: %s\r\nSubject: %s\r\nDate: %s\r\nMIME-Version: 1.0\r\nContent-Type: multipart/related; boundary=%s\r\n\r\n",
		de.String(), destino, mime.BEncoding.Encode("UTF-8", asunto), time.Now().Format(time.RFC1123Z), w.Boundary())

	parte, _ := w.CreatePart(textproto.MIMEHeader{
		"Content-Type":              {"text/html; charset=UTF-8"},
		"Content-Transfer-Encoding": {"base64"},
	})
	parte.Write(base64Lineas([]byte(fmt.Sprintf(cuerpo, html.EscapeString(p.nombre), p.numero))))

	parte, _ = w.CreatePart(textproto.MIMEHeader{
		"Content-Type":              {"image/jpeg"},
		"Content-Transfer-Encoding": {"base64"},
		"Content-ID":                {"<imagen>"},
		"Content-Disposition":       {`inline; filename="Imagen.jpeg"`},
	})
	parte.Write(base64Lineas(imagen))
	w.Close()
	return b.Bytes()
}

// base64Lineas codifica en base64 con líneas de 76 caracteres, como exige MIME.
func base64Lineas(datos []byte) []byte {
	s := base64.StdEncoding.EncodeToString(datos)
	var b bytes.Buffer
	for len(s) > 76 {
		b.WriteString(s[:76] + "\r\n")
		s = s[76:]
	}
	b.WriteString(s + "\r\n")
	return b.Bytes()
}
