package storage

// Open opens the production storage engine. Non-empty unrecognised directories are rejected.
func Open(cfg Config) (Engine, error) { return NewSegmentStorage(cfg) }
