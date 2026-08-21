# Design

High level design for tools and workflows in Cram.

## Resources

- Topic: learning material.
- Concept: One thing the user learns, derived from a topic. Cram will mark a
  concept as due when it's ready for use in a quiz. Either atomic or
  integrative.
- Atomic concept: The smallest piece of knowledge that is worth learning on its
  own.
- Integrative concept: Relates two or more concepts that the user mastered.
- Attempt: The user's attempt at answering a question you asked, scored between
  0 and 100.

A concept is mastered while its most recent attempt passed. `concept_list`
reports mastery per concept. The model builds an integrative concept only from
mastered concepts.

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
