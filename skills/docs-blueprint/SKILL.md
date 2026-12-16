---
name: docs-blueprint
description: Decides where a fact belongs in the Dagger docs and how much of it to write, using docs/blueprint.toml. Use before adding to or changing any page under docs/current_docs, when a code change might need documenting, and when reviewing a docs change for placement or scope.
---

# Docs Blueprint

`docs/blueprint.toml` draws the boundaries of the docs. Read it in full before
touching a page. It is short.

Three questions come before any writing. The blueprint answers the first and
third. Other skills answer the second.

| Question | Answered by |
| --- | --- |
| Where does it go? | `[[route]]` in the blueprint |
| How is it written? | `docs-writing-style` and `docs/STYLE_GUIDE.md` |
| How much of it? | The route's `depth` and the ladder below |

## State the fact first

Write down, in one sentence each, every fact that is new or changed for
someone using Dagger. A feature is often several facts: a new flag, a new
setting and a new thing a reader can do are three facts and may route to three
places.

Route facts, not features and not pull requests.

## Where it goes

Read the `[[route]]` entries top to bottom. The first `if` that is true of the
fact wins. Stop reading there.

The order is deliberate. A new flag on `dagger check` matches the CLI route
before it reaches the `using` route, so it goes to the generated reference and
earns prose in `using` only if the ladder says so.

- **`to` names a section.** Pick the page inside it whose frontmatter
  `description` covers the fact. If none does, that is rung 6 on the ladder.
- **`to = "nowhere"`.** Document nothing.
- **`to = "unplaced"`.** The docs have no home for this yet. Do not put it on
  the nearest page. Report it and stop.
- **No route matches.** Same as unplaced.
- **Two pages in the section could both hold it.** Their descriptions overlap.
  Report that. Do not write the fact twice.

## How much

Take the lowest rung that serves the reader named on the route.

1. **Nothing.** Not visible to a user.
2. **Changelog only.** A fix, or a behavior change nobody has to learn.
3. **Reference only.** A new flag, field, type or config key. For generated
   reference this means no prose at all.
4. **A sentence or an example on an existing page.** The fact changes how a
   reader does something the page already covers.
5. **A new section on an existing page.** A new thing a reader can do inside
   what the page's description already covers.
6. **A new page or a new journey step.** This changes the blueprint. Propose
   the change and wait for a person to accept it.

Most facts stop at rung 2 or 3. Three questions settle the rest:

- **Does a reader on one of the blueprint's journeys do anything differently?**
  If not, stop at rung 3.
- **Is it the default or an option?** Options go to reference. Defaults earn
  prose.
- **Does the page already cover the task this changes?** Then edit the sentence
  that is there. Do not add one beside it.

The route's `depth` caps the rung. A route whose depth says "the common path
with one example" does not take a second example, however useful it looks.

## Say what was decided

Before writing, state the decision for each fact, and put the same lines in
the pull request description:

```text
Fact:  `dagger check` skips checks listed in check.skip
Route: reference/config-files (a key in dagger.toml)
Rung:  3, one table row
```

A reviewer can check placement from these lines without reading the diff.

## When the blueprint changes

The blueprint changes when the shape of the docs changes: a new section, a
moved boundary, a new journey or journey step, a new reader. It does not
change when a feature lands inside an existing route.

Keep it a map. A route says what belongs in a section and how deep the section
goes. It never says what a page contains. If a line would need rewording each
time the product gains a feature, it belongs on a page.

A blueprint change goes in its own commit, ahead of the pages that depend on
it, so it can be reviewed alone.

## Check against limits

After writing, read `[limits]` and confirm the change breaks none of them.
