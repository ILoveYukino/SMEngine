CREATE EXTENSION IF NOT EXISTS vector;

ALTER TABLE memory_items
  ADD COLUMN IF NOT EXISTS embedding vector(1024);

CREATE INDEX IF NOT EXISTS memory_items_embedding_hnsw_idx
  ON memory_items USING hnsw (embedding vector_cosine_ops);
