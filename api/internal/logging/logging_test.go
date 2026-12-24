package logging

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFileKeepsPreviousLogs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "api.log")
	var out bytes.Buffer
	New(&out, path).Info("primeiro", "paymentId", "pay_1")
	New(&out, path).Info("segundo") // o serviço reiniciou
	file, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(file) != out.String() || strings.Count(string(file), "\n") != 2 || !strings.Contains(string(file), `"paymentId":"pay_1"`) {
		t.Fatalf("arquivo = %s\nsaída = %s", file, out.String())
	}
}

func TestWithoutFileStillLogs(t *testing.T) {
	for name, path := range map[string]string{"desligado": "", "pasta inexistente": filepath.Join(t.TempDir(), "nao", "existe.log")} {
		var out bytes.Buffer
		New(&out, path).Info("no ar")
		if !strings.Contains(out.String(), "no ar") {
			t.Errorf("%s: saída = %s", name, out.String())
		}
		if warned := strings.Contains(out.String(), "o arquivo não abriu"); warned != (path != "") {
			t.Errorf("%s: aviso = %v", name, warned)
		}
	}
}
