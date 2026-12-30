package oci_test

import (
	"context"
	"iter"
	"testing"
	"time"

	"github.com/ohseeeye/oci"
)

// Embedding Funcs supplies the stable API while TagHistory remains optional.
type tagHistoryRegistry struct{ *oci.Funcs }

func (*tagHistoryRegistry) TagHistory(context.Context, string, string, *oci.TagHistoryParameters) iter.Seq2[oci.Descriptor, error] {
	return oci.SliceSeq([]oci.Descriptor{})
}

var _ oci.TagHistory = (*tagHistoryRegistry)(nil)
var _ oci.Registry = (*oci.Funcs)(nil)

func TestTagHistoryParameters(t *testing.T) {
	zero := 0
	params := oci.TagHistoryParameters{
		Limit:  &zero,
		Before: time.Date(2026, time.January, 2, 0, 0, 0, 0, time.UTC),
		Since:  time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC),
	}
	if params.Limit == nil || *params.Limit != 0 || params.Before.IsZero() || params.Since.IsZero() {
		t.Fatal("tag history parameters did not preserve optional filters")
	}
	var registry oci.Registry = &tagHistoryRegistry{Funcs: &oci.Funcs{}}
	if _, ok := registry.(oci.TagHistory); !ok {
		t.Fatal("registry does not expose TagHistory")
	}
}

type transparentWrapper struct {
	oci.Registry
}

func (w transparentWrapper) Unwrap() oci.Registry { return w.Registry }

type opaqueWrapper struct {
	oci.Registry
}

type cyclicWrapper struct {
	oci.Registry
}

func (w *cyclicWrapper) Unwrap() oci.Registry { return w }

type customCap interface{ CustomTag() string }

type customRegistry struct {
	*oci.Funcs
	tag string
}

func (c *customRegistry) CustomTag() string { return c.tag }

type outerCustomWrapper struct {
	oci.Registry
	tag string
}

func (w *outerCustomWrapper) Unwrap() oci.Registry { return w.Registry }
func (w *outerCustomWrapper) CustomTag() string    { return w.tag }

func TestAsAndUnwrapper(t *testing.T) {
	if _, ok := oci.As[oci.TagHistory](nil); ok {
		t.Fatal("As(nil) unexpectedly matched")
	}

	inner := &tagHistoryRegistry{Funcs: &oci.Funcs{}}
	wrapped := transparentWrapper{Registry: transparentWrapper{Registry: inner}}
	got, ok := oci.As[oci.TagHistory](wrapped)
	if !ok || got != inner {
		t.Fatalf("As[TagHistory](wrapped) = (%v, %t); want inner", got, ok)
	}

	// Non-Unwrapper stops traversal cleanly (guards cannot be bypassed).
	opaque := opaqueWrapper{Registry: inner}
	if _, ok := oci.As[oci.TagHistory](opaque); ok {
		t.Fatal("As[TagHistory] bypassed opaque wrapper")
	}

	// Outermost implementation wins over inner implementation.
	innerCap := &customRegistry{Funcs: &oci.Funcs{}, tag: "inner"}
	outerCap := &outerCustomWrapper{Registry: innerCap, tag: "outer"}
	capGot, ok := oci.As[customCap](transparentWrapper{Registry: outerCap})
	if !ok || capGot.CustomTag() != "outer" {
		t.Fatalf("As[customCap] = (%v, %t); want outer", capGot, ok)
	}

	// Self-referencing Unwrap does not infinite loop.
	cyc := &cyclicWrapper{FuncsOrNil()}
	if _, ok := oci.As[oci.TagHistory](cyc); ok {
		t.Fatal("cyclic wrapper unexpectedly matched TagHistory")
	}
}

func FuncsOrNil() oci.Registry { return &oci.Funcs{} }
