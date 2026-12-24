package webhook

import (
	"fmt"
	"net/http"
	"testing"
	"time"
)

// Assinaturas calculadas fora deste código, com openssl.
const (
	body = `{"id":"evt_1"}`
	unix = 1800000000

	atlasHex  = "1cca88aa490c51f270b74c3e4a111bf8cd840e0a4c744a07b84bc1e359fc946a"
	borealHex = "1165565ceac8af81bab2672b603fbf03cc8b4e635ab40470bd594d77e19e2d26"
)

func TestAtlasSignature(t *testing.T) {
	now := time.Unix(unix, 0)
	valid := fmt.Sprintf("t=%d,v1=%s", unix, atlasHex)
	for name, tc := range map[string]struct {
		header, body, secret string
		now                  time.Time
		want                 bool
	}{
		"válida":               {valid, body, "segredo", now, true},
		"com espaço":           {fmt.Sprintf("t=%d, v1=%s", unix, atlasHex), body, "segredo", now, true},
		"segunda é a válida":   {fmt.Sprintf("t=%d,v1=00,v1=%s", unix, atlasHex), body, "segredo", now, true},
		"ausente":              {"", body, "segredo", now, false},
		"sem hora":             {"v1=" + atlasHex, body, "segredo", now, false},
		"sem assinatura":       {fmt.Sprintf("t=%d", unix), body, "segredo", now, false},
		"assinatura vazia":     {fmt.Sprintf("t=%d,v1=", unix), body, "segredo", now, false},
		"assinatura cortada":   {valid[:len(valid)-2], body, "segredo", now, false},
		"não é hexadecimal":    {fmt.Sprintf("t=%d,v1=zz", unix), body, "segredo", now, false},
		"hora trocada":         {fmt.Sprintf("t=%d,v1=%s", unix+1, atlasHex), body, "segredo", now, false},
		"corpo trocado":        {valid, body + " ", "segredo", now, false},
		"outro segredo":        {valid, body, "outro", now, false},
		"antiga":               {valid, body, "segredo", now.Add(6 * time.Minute), false},
		"do futuro":            {valid, body, "segredo", now.Add(-6 * time.Minute), false},
		"assinatura do Boreal": {fmt.Sprintf("t=%d,v1=%s", unix, borealHex), body, "segredo", now, false},
	} {
		h := http.Header{"Atlas-Signature": {tc.header}}
		if got := Atlas(tc.secret)(h, []byte(tc.body), tc.now); got != tc.want {
			t.Errorf("%s: %v, esperava %v", name, got, tc.want)
		}
	}
}

func TestBorealSignature(t *testing.T) {
	for name, tc := range map[string]struct {
		header, body, secret string
		want                 bool
	}{
		"válida":            {borealHex, body, "segredo", true},
		"ausente":           {"", body, "segredo", false},
		"cortada":           {borealHex[:62], body, "segredo", false},
		"não é hexadecimal": {"zz", body, "segredo", false},
		"corpo trocado":     {borealHex, body + " ", "segredo", false},
		"outro segredo":     {borealHex, body, "outro", false},
	} {
		h := http.Header{"X-Boreal-Signature": {tc.header}}
		if got := Boreal(tc.secret)(h, []byte(tc.body), time.Now()); got != tc.want {
			t.Errorf("%s: %v, esperava %v", name, got, tc.want)
		}
	}
}

func TestVerifiersNeedEverySecret(t *testing.T) {
	if _, err := NewVerifiers(map[string]string{"atlas": "a", "boreal": "b"}); err != nil {
		t.Fatal(err)
	}
	if _, err := NewVerifiers(map[string]string{"atlas": "a", "boreal": ""}); err == nil {
		t.Fatal("aceitou um segredo vazio")
	}
}
