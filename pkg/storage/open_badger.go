//go:build !peeksegments

package storage

func Open(cfg Config) (Engine, error) { return NewBadgerStorage(cfg) }
