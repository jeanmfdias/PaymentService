// Package logging monta o log do serviço.
package logging

import (
	"io"
	"log/slog"
	"os"
)

// New registra em JSON em out e, se path não for vazio, também no arquivo, sempre
// no fim dele. Um arquivo que não abre não impede o serviço de subir: cobrar
// importa mais do que guardar o log, que continua em out.
func New(out io.Writer, path string) *slog.Logger {
	if path == "" {
		return slog.New(slog.NewJSONHandler(out, nil))
	}
	// O_APPEND porque dois workers podem escrever no mesmo arquivo.
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		log := slog.New(slog.NewJSONHandler(out, nil))
		log.Warn("logs só na saída padrão: o arquivo não abriu", "error", err)
		return log
	}
	return slog.New(slog.NewJSONHandler(io.MultiWriter(out, file), nil))
}
