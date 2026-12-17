// internal/server/handover_signature.go
// Spec 2026-12-10-inventory-dokumen-bukti §T D-A: bentuk nilai tanda tangan
// digital bukti serah terima — PERSIS SignatureValue komponen CPPT
// (clinical_form.go:403-416): {strokes, name, at}; isi strokes disimpan
// mentah (tidak ditafsirkan). Dipakai juga oleh plan-02 (bukti serah terima).
package server

import (
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// Kode error yang dipetakan handler ke 400 gin.H{"error": <kode>}.
var (
	errSignatureRequired    = errors.New("signature_required")
	errReceiverNameRequired = errors.New("receiver_name_required")
)

// HandoverSignature — bentuk nilai tanda tangan digital (spec §T D-A): PERSIS
// SignatureValue komponen CPPT {strokes, name, at}; isi strokes disimpan
// mentah (tidak ditafsirkan).
type HandoverSignature struct {
	Strokes []json.RawMessage `json:"strokes"`
	Name    string            `json:"name"`
	At      string            `json:"at"`
}

// parseHandoverSignature: objek JSON; strokes array >= 1; name non-kosong;
// at RFC3339 (pola validator signature clinical_form.go).
func parseHandoverSignature(raw json.RawMessage) (*HandoverSignature, error) {
	var sig HandoverSignature
	if err := json.Unmarshal(raw, &sig); err != nil {
		return nil, errSignatureRequired
	}
	if len(sig.Strokes) < 1 || strings.TrimSpace(sig.Name) == "" {
		return nil, errSignatureRequired
	}
	if _, err := time.Parse(time.RFC3339, sig.At); err != nil {
		return nil, errSignatureRequired
	}
	return &sig, nil
}

// validateReceiverName: 3..100 karakter setelah TrimSpace
// (CHECK handover_proof.receiver_name, migration 000134).
func validateReceiverName(name string) error {
	n := len([]rune(strings.TrimSpace(name)))
	if n < 3 || n > 100 {
		return errReceiverNameRequired
	}
	return nil
}
