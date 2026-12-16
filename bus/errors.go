package bus

import (
	"errors"
	"fmt"
	"time"
)

// Code is what a caller is told when something is refused. Codes carry no
// name nor text of anyone else's, and what doesn't exist answers like what
// isn't yours.
type Code string

// The codes.
const (
	CodeBadPass    Code = "pase_invalido"
	CodeExpired    Code = "pase_caducado"
	CodeRevoked    Code = "revocado"
	CodeForbidden  Code = "sin_permiso"
	CodeSpace      Code = "espacio_fuera_del_pase"
	CodeNotEntered Code = "no_has_entrado"
	CodeNotFound   Code = "no_existe"
	CodeNoTarget   Code = "sin_destino"
	CodeAmbiguous  Code = "destino_ambiguo"
	CodeBadInput   Code = "dato_invalido"
	CodeNoMethod   Code = "metodo_desconocido"
	CodeTooMany    Code = "demasiadas_peticiones"
	CodeFull       Code = "sin_sitio"
	CodeOtherRetry Code = "reintento_distinto"
	CodeSuspended  Code = "organizacion_parada"
	CodeBusy       Code = "ocupado"
	CodeExists     Code = "ya_existe"
	CodeInternal   Code = "interno"
)

// Error is a refusal.
type Error struct {
	Code Code
	// Field is the field of the request that was wrong, when one was.
	Field string
	// Retry is when to come back, for CodeTooMany and CodeBusy.
	Retry time.Duration
	// why is for the service's log.
	why string
	err error
}

func (e *Error) Error() string {
	s := string(e.Code)
	if e.Field != "" {
		s += " (" + e.Field + ")"
	}
	if e.why != "" {
		s += ": " + e.why
	}
	if e.err != nil {
		s += ": " + e.err.Error()
	}
	return s
}

func (e *Error) Unwrap() error { return e.err }

func refuse(c Code) error { return &Error{Code: c} }

func badField(field string, err error) error {
	return &Error{Code: CodeBadInput, Field: field, err: err}
}

func internal(err error) error { return &Error{Code: CodeInternal, err: err} }

// CodeOf is the code of an error; one that isn't a refusal is internal.
func CodeOf(err error) Code {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return CodeInternal
}

func wrapf(format string, a ...any) error { return fmt.Errorf(format, a...) }
