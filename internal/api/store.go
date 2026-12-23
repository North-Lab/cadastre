package api

import (
	"context"

	"github.com/North-Lab/cadastre/internal/owners"
)

// readFrom opens one part of the replicated state and reads it.
func readFrom[S, T any](open func() (S, error), read func(S) (T, error)) (*body[T], error) {
	store, err := open()
	if err != nil {
		return nil, toHTTP(err)
	}
	result, err := read(store)
	if err != nil {
		return nil, toHTTP(err)
	}
	return &body[T]{result}, nil
}

// changeWith makes a change to one part of the replicated state.
func changeWith[C, T any](ctx context.Context, apply func(owners.Owner, C) (C, error), change C, result func(C) T) (*body[T], error) {
	applied, err := apply(writerOf(ctx), change)
	if err != nil {
		return nil, toHTTP(err)
	}
	return &body[T]{result(applied)}, nil
}

func deleteWith[C any](ctx context.Context, apply func(owners.Owner, C) (C, error), change C) (*struct{}, error) {
	_, err := apply(writerOf(ctx), change)
	return nil, toHTTP(err)
}

// convert never returns nil, which JSON would show as null.
func convert[From, To any](all []From, one func(From) To) []To {
	converted := make([]To, len(all))
	for i, from := range all {
		converted[i] = one(from)
	}
	return converted
}

func listed(texts []string) []string { return append([]string{}, texts...) }
