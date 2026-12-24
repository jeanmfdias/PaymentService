package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

const maxBodyBytes = 64 << 10

// readJSON é mais rígida que o encoding/json, porque um corpo ambíguo não deve
// virar cobrança: recusa campo desconhecido, campo repetido e texto inválido.
func readJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		return err
	}
	if !utf8.Valid(body) {
		return errors.New("o corpo não é UTF-8")
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("conteúdo depois do JSON")
	}
	if hasLoneSurrogate(body) {
		return errors.New("escape Unicode inválido")
	}
	return checkRepeatedFields(body)
}

// hasLoneSurrogate procura escapes como \ud800 sem o par. O encoding/json troca
// todos pelo mesmo caractere, e corpos diferentes teriam o mesmo hash. Exige um
// JSON já validado: todo \u tem quatro dígitos.
func hasLoneSurrogate(body []byte) bool {
	unit := func(i int) rune { // valor do \uXXXX em i, ou -1 se não houver
		if i+6 > len(body) || body[i] != '\\' || body[i+1] != 'u' {
			return -1
		}
		v, err := strconv.ParseUint(string(body[i+2:i+6]), 16, 16)
		if err != nil {
			return -1
		}
		return rune(v)
	}
	for i := 0; i < len(body); i++ {
		if body[i] != '\\' {
			continue
		}
		if r := unit(i); utf16.IsSurrogate(r) {
			if utf16.DecodeRune(r, unit(i+6)) == utf8.RuneError {
				return true
			}
			i += 6
		}
		i++ // o caractere escapado, que pode ser outra barra
	}
	return false
}

// checkRepeatedFields compara sem diferenciar maiúsculas, como o encoding/json:
// para ele, "AMOUNT" depois de "amount" substitui o valor em silêncio.
func checkRepeatedFields(body []byte) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	if start, err := dec.Token(); err != nil || start != json.Delim('{') {
		return errors.New("o corpo deve ser um objeto JSON")
	}
	var seen []string
	for dec.More() {
		token, err := dec.Token()
		if err != nil {
			return err
		}
		name, _ := token.(string)
		if slices.ContainsFunc(seen, func(other string) bool { return strings.EqualFold(name, other) }) {
			return errors.New("campo repetido")
		}
		seen = append(seen, name)
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return err
		}
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

type errorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]errorBody{"error": {Code: code, Message: message}})
}
