Shared instruction-record fixtures, one per dialect (2026-12-02). Each lists the
request body and the instruction records every connector must send for it, in
order: source_kind, source (the exact field path) and the body path written back.
The text of each record is the value at that path. Copied verbatim into each
connector's test data; update every copy together.
