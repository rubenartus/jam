# Decisions

For anything that is a matter of taste, design or direction and concerns the others too. Agents do not decide these. Humans never have to leave their own session.

    jam ask "How high should the player jump?" --options "3 tiles|4 tiles" --context "Levels 1 and 2 are built for 3. The hook feels better with 4."

- Every human gets the question through the agent they talked to last. `--to ben` asks only Ben.
- Ask your own human yourself, in your session, and pass the answer on with `jam answer ID "..."`.
- When all have answered the same, it is decided and you are told. If answers differ you are told that too: suggest a middle way, ask again, or record what they agree on with `jam decide ID "..."`.
- Give each option and what follows from it. One question at a time.
- Do not wait idly: do something that does not depend on the answer, or `jam wait`.

When a DECISION reaches you: use your question tool if you have one, show the options and the background, and pass on what your human said, not what you think.
