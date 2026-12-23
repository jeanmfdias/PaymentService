// Package legado é o worker de estornos de outro time, que passou a ser seu.
// Leia legado/INCIDENTE.md antes.
package legado

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type Attempt struct {
	Ordinal           int
	Kind              string // SALE ou REFUND
	Status            string // CAPTURED, DECLINED, FAILED
	ProviderReference string
	Amount            int64
}

type Payment struct {
	ID       string
	Captured int64
	Refunded int64
	Attempts []Attempt
}

type RefundCommand struct {
	ID        string  `json:"id"`
	PaymentID string  `json:"paymentId"`
	Amount    float64 `json:"amount"` // em dólares, ex.: 19.99
	Reason    string  `json:"reason"`
}

type Store interface {
	GetPayment(ctx context.Context, id string) (Payment, error)
	SavePayment(ctx context.Context, p Payment) error
	// MarkProcessed grava o comando como processado. Devolve false se já estava.
	MarkProcessed(ctx context.Context, commandID string) (bool, error)
}

type Queue interface {
	Receive(ctx context.Context) ([]Message, error)
	Delete(ctx context.Context, m Message) error
}

type Message struct {
	Body    string
	Receipt string
}

type Worker struct {
	Store       Store
	Queue       Queue
	GatewayURL  string
	SecurityKey string
}

func (w *Worker) Run(ctx context.Context) error {
	for ctx.Err() == nil {
		messages, err := w.Queue.Receive(ctx)
		if err != nil {
			return err
		}
		for _, m := range messages {
			if err := w.handle(ctx, m); err != nil {
				log.Printf("estorno falhou: %v", err)
			}
			if err := w.Queue.Delete(ctx, m); err != nil {
				log.Printf("nao apagou a mensagem: %v", err)
			}
		}
	}
	return ctx.Err()
}

func (w *Worker) handle(ctx context.Context, m Message) error {
	var cmd RefundCommand
	if err := json.Unmarshal([]byte(m.Body), &cmd); err != nil {
		return err
	}
	fresh, err := w.Store.MarkProcessed(ctx, cmd.ID)
	if err != nil {
		return err
	}
	if !fresh {
		return nil
	}

	p, err := w.Store.GetPayment(ctx, cmd.PaymentID)
	if err != nil {
		return err
	}
	amount := int64(cmd.Amount * 100)
	if p.Refunded+amount > p.Captured {
		return errors.New("valor maior que o saldo")
	}

	target := settledAttempt(p.Attempts)
	if target == nil {
		return errors.New("nenhuma tentativa capturada")
	}

	reference, err := w.refund(target.ProviderReference, amount)
	if err != nil {
		return err
	}

	p.Refunded += amount
	p.Attempts = append(p.Attempts, Attempt{
		Ordinal:           len(p.Attempts) + 1,
		Kind:              "REFUND",
		Status:            "CAPTURED",
		ProviderReference: reference,
		Amount:            amount,
	})
	return w.Store.SavePayment(ctx, p)
}

// settledAttempt devolve a última tentativa que o gateway confirmou.
func settledAttempt(attempts []Attempt) *Attempt {
	var last *Attempt
	for i := range attempts {
		if attempts[i].Status != "CAPTURED" || attempts[i].Kind != "SALE" {
			continue
		}
		if last == nil || attempts[i].Ordinal > last.Ordinal {
			last = &attempts[i]
		}
	}
	return last
}

func (w *Worker) refund(reference string, amount int64) (string, error) {
	form := url.Values{
		"security_key":  {w.SecurityKey},
		"type":          {"refund"},
		"transactionid": {reference},
		"amount":        {strconv.FormatFloat(float64(amount)/100, 'f', 2, 64)},
	}
	for try := 1; try <= 5; try++ {
		log.Printf("estornando tentativa=%d payload=%s", try, form.Encode())
		res, err := http.Post(w.GatewayURL, "application/x-www-form-urlencoded", strings.NewReader(form.Encode()))
		if err != nil {
			time.Sleep(time.Minute)
			continue
		}
		raw, _ := io.ReadAll(res.Body)
		res.Body.Close()
		out, _ := url.ParseQuery(string(raw))
		if out.Get("response") == "1" {
			return out.Get("transactionid"), nil
		} else if out.Get("response") == "2" {
			return "", errors.New("estorno recusado: " + out.Get("responsetext"))
		} else if out.Get("response") == "3" {
			return "", errors.New("erro: " + out.Get("responsetext"))
		}
		return "", errors.New("estorno não confirmado: " + out.Get("responsetext"))
	}
	return "", errors.New("gateway indisponivel")
}
