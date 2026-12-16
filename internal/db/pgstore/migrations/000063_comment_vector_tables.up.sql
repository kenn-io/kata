DO $$
BEGIN
  IF to_regclass('issue_vector_mirror') IS NOT NULL THEN
    CREATE TABLE comment_vector_mirror (
      comment_uid      TEXT PRIMARY KEY,
      issue_uid        TEXT NOT NULL,
      project_uid      TEXT NOT NULL,
      content          TEXT NOT NULL,
      content_revision BIGINT NOT NULL
    );

    CREATE TABLE comment_vector_generations (
      id BIGINT GENERATED ALWAYS AS IDENTITY (SEQUENCE NAME comment_vector_generations_ordinal_seq) PRIMARY KEY,
      gen_key    TEXT NOT NULL UNIQUE,
      fingerprint TEXT NOT NULL,
      dimension INTEGER NOT NULL,
      state      TEXT NOT NULL
    );

    CREATE TABLE comment_vector_stamps (
      generation_id BIGINT NOT NULL REFERENCES comment_vector_generations(id) ON DELETE CASCADE,
      doc_key TEXT NOT NULL REFERENCES comment_vector_mirror(comment_uid) ON DELETE CASCADE,
      revision BIGINT NOT NULL,
      PRIMARY KEY(generation_id, doc_key)
    );

    CREATE TABLE comment_vector_chunks (
      generation_id BIGINT NOT NULL REFERENCES comment_vector_generations(id) ON DELETE CASCADE,
      doc_key TEXT NOT NULL REFERENCES comment_vector_mirror(comment_uid) ON DELETE CASCADE,
      chunk_index INTEGER NOT NULL,
      embedding  public.halfvec NOT NULL,
      PRIMARY KEY(generation_id, doc_key, chunk_index)
    );
    CREATE INDEX idx_comment_vector_chunks_generation ON comment_vector_chunks(generation_id);
    CREATE INDEX idx_comment_vector_chunks_doc_key ON comment_vector_chunks(doc_key);
    CREATE INDEX idx_comment_vector_stamps_doc_key ON comment_vector_stamps(doc_key);
  END IF;
END $$;
