package queue

import (
	"encoding/json"
	"testing"
)

// O formato do pagamento não pode mudar: há mensagens antigas na fila durante um
// deploy.
func TestMessageFormat(t *testing.T) {
	for id, want := range map[string]string{"pay_1": `{"paymentId":"pay_1"}`, "ref_1_2": `{"refundId":"ref_1_2"}`, "sub_1": `{"subscriptionId":"sub_1"}`} {
		if got, err := json.Marshal(newMessage(id)); err != nil || string(got) != want {
			t.Errorf("%s = %s (%v), esperava %s", id, got, err, want)
		}
	}
}
