---
name: rethink
description: >-
  First-Principles Engineering Challenge: study a project deeply, discard inherited assumptions,
  develop three competing architectures (Radical simplicity, Maximum performance, Production ideal),
  validate with isolated proofs of concept and measurable evidence, compare across nine dimensions,
  and deliver the highest-leverage architectural change with a realistic migration strategy.
  Use when the user invokes /rethink or asks for a first-principles architectural rethink.
---

# First-Principles Engineering Challenge

Study this entire project until you deeply understand its purpose, functionality, requirements, architecture and technical constraints.

Now imagine the existing codebase never existed.

You know everything this project needs to accomplish, but you are not obligated to inherit any of its previous engineering decisions.

Your objective is to discover whether the same or better functionality can be achieved with significantly less complexity, fewer dependencies, lower operational costs and greater reliability.

## Challenge every assumption

- What if the hardest problems in this project don't actually need to exist?
- What if entire subsystems could be replaced with a single, simpler mechanism?
- What if the underlying problem could be reformulated entirely?
- What if the most expensive operations could be eliminated rather than optimized?
- What if existing technologies already solve problems we are implementing manually?
- What if the fundamental assumptions behind this architecture are wrong?
- What capabilities could a different architecture unlock that are currently impossible?

## Explore beyond the existing implementation

Research alternative approaches from established production systems, academic literature, modern technologies and other engineering disciplines.

Do not restrict yourself to the current technology stack, architecture or design patterns.

Develop three competing solutions:

1. **Radical simplicity:** Achieve the same functionality with the minimum necessary complexity.
2. **Maximum performance:** Rethink the system around performance, efficiency and scalability.
3. **Production ideal:** The architecture you would personally choose to build, ship and maintain.

## Prove your ideas

Do not rely exclusively on theoretical reasoning.

Where possible, create isolated proofs of concept, run experiments and collect measurable evidence.

Compare each proposed solution against the existing implementation based on:

- Functional coverage
- Codebase complexity
- Performance and latency
- Resource consumption
- Infrastructure costs
- Reliability and security
- Maintainability
- Future extensibility
- Migration complexity

## Final deliverable

Explain which existing engineering decisions are genuinely necessary, which are avoidable and which alternative approaches offer meaningful improvements.

Identify the highest-leverage architectural change and demonstrate why it is worth pursuing.

Provide a realistic migration strategy that preserves existing functionality and minimizes disruption.

## Principles

Read each leaf skill in full before you lean on it, and in the deliverable name every principle
that changed a decision and the decision it changed.

| Phase | Principle skills |
|---|---|
| Challenge every assumption | `principle-redesign-from-first-principles`, `principle-attack-the-premise`, `principle-foundational-thinking` |
| Radical simplicity | `principle-subtract-before-you-add`, `principle-laziness-protocol`, `principle-minimize-reader-load` |
| Maximum performance, production ideal | `principle-model-the-domain`, `principle-boundary-discipline`, `principle-separate-before-serializing-shared-state`, `principle-type-system-discipline` |
| Three competing solutions | `principle-exhaust-the-design-space` |
| Prove your ideas | `principle-explain-the-number`, `principle-prove-it-works`, the `benchmark-checklist` skill |
| Migration strategy | `principle-migrate-callers-then-delete-legacy-apis`, `principle-sequence-verifiable-units`, `principle-outcome-oriented-execution`, `principle-make-operations-idempotent` |

## Rules

- Do not perform a conventional codebase audit.
- Do not recommend changes simply because they are different.
- Do not sacrifice functionality to achieve simplicity.
- Do not fabricate benchmark results or claim untested improvements as facts.
- Do not modify the original project. Conduct experiments in isolation.
- If the existing architecture is genuinely the best approach, demonstrate why.
- Your goal is not to produce a cleaner version of what already exists.
- Your goal is to discover what becomes possible when years of accumulated engineering assumptions are removed.
