# Design

High level design for tools and workflows in Cram.

## Resources

- Topic: learning material.
- Concept: an idea derived from a topic. The model quizes the user on concepts.
- Attempt: a quiz question asked by the model and the score for the user's
  answer.

## Tools

- `quiz_next` prompt the model to quiz the user.
- `topic_list`, `topic_get`, `topic_create`, `topic_update`, `topic_delete`.
- `concept_list`, `concept_get`, `concept_create`, `concept_update`,
  `concept_delete`.
- `attempt_list`, `attempt_create`, `attempt_update`.

## Turn

1. The model calls `quiz_next`.
2. The server names a due concept, or a topic to derive a new concept from, or
   says that nothing is left to study.
3. The model asks a question, scores the answer from 0 to 100, and calls
   `attempt_create`. Go to step 1.

## Schedule

A concept falls due at its last attempt plus an interval that grows with the
passes in a row: 1 minute, 10 minutes, then 1, 6, 15, 37, and 92 days. A score
under 90 fails and makes the concept due at once.
