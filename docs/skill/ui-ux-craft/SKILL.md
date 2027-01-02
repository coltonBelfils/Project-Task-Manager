---
name: ui-ux-craft
description: Use when building, modifying, or reviewing any human-facing interface—web UI, CLI output, interactive prompts, API ergonomics, or error messages. Sets the design, usability, state coverage, and accessibility bar. Do NOT use for pure backend or data-layer changes with no user-facing surface.
---

# UI/UX & Product Craft

Treat every human-facing surface—web UI, CLI output, error messages, and API ergonomics—as a product design problem. Good UX is intentional, calm, legible, and trustworthy under failure.

## 1. Intentional Aesthetic Over Generic "AI Slop"

- **Respect and elevate the project's visual language.** Reuse existing design tokens, typography, spacing rhythm, and surface hierarchy. Introduce new visual patterns only when the content genuinely calls for them.
- **Clarity and restraint over clutter.** Avoid nested card grids, redundant badges, decorative icons that add no signal, and overcrowded toolbars. Let whitespace, alignment, and typography carry structure.
- **Deliberate typography and contrast.** Use clear visual hierarchy (title, supporting context, metadata, primary action) with readable line lengths, tabular numbers where values align, and strong contrast in both light and dark themes.

## 2. User Mental Model & Flow Ergonomics

- **Design for how users think, not how the database is shaped.** Use plain, human labels rather than internal identifiers or enum names.
- **Progressive disclosure.** Surface the 80% workflow cleanly and tuck advanced, rare, or destructive controls behind secondary menus, expandable sections, or focused dialogs.
- **Sensible defaults & low friction.** Pre-select the right scope, remember harmless view preferences, focus the primary input when opening dialogs/editors, and minimize repetitive clicks.
- **Actionable copy.** Empty descriptions, helper text, and error messages should answer *what happened* and *what to do next*.

## 3. Design Every State, Not Just the Happy Path

Before calling a UI change done, explicitly check:

- **Empty states:** Orient the user clearly and offer the obvious next action instead of a blank screen.
- **Loading & pending states:** Avoid layout jitter, show calm progress feedback, and prevent accidental double-submission.
- **Error & conflict states:** Render errors inline and recoverably while preserving the user's typed input and drafts.
- **Extreme data:** Very long titles/URLs (wrap or truncate cleanly without breaking layout), 0 items, hundreds of items, missing optional fields.
- **Live updates:** When background refreshes or SSE updates happen, preserve open editors, scroll position, and focus.

## 4. Accessibility, Keyboard & Responsive Craft

- **Semantic structure & labels.** Use native buttons, links, form controls, headings, and explicit `aria-label` / associated `<label>` elements rather than clickable `<div>` soup.
- **Keyboard-first.** Every action works via keyboard (`Tab`, `Enter`, `Escape`, arrow keys where expected) with clearly visible focus rings and clean focus restoration when dialogs or drawers close.
- **Responsive layouts.** Verify narrow and wide viewports—controls wrap cleanly without horizontal page overflow or clipped buttons.
- **Motion & feedback respect.** Keep transitions fast and subtle, and respect `prefers-reduced-motion`.

## 5. Safe, Confident Interactions

- **Immediate feedback.** Acknowledge actions promptly (inline state change, optimistic clarity, or concise toast) and keep destructive actions visually distinct.
- **Protect unsaved work.** Guard drafts against accidental reloads or concurrent edits (conflict banners rather than silent overwrites).
- **Clear confirmation for irreversible actions.** Name exactly what will be affected and the scope (e.g., all projects vs. this project) before archiving, deleting, or resetting.

## 6. Pre-Ship UI Finish Pass

Before calling a UI change done, run one quick pass in order:

1. **Distill:** remove redundant chrome, nested frames, decorative clutter, and low-signal badges.
2. **Harden:** test empty, loading, error, long-text/overflow, missing-field, and narrow-viewport states.
3. **Clarify:** rewrite vague or robotic labels, helper text, and errors into plain human guidance.
4. **Verify live & remember:** when browser or preview tools are available, inspect the rendered DOM, console errors, keyboard focus order, and narrow/wide viewports instead of guessing from CSS; record lasting design tokens or rules in a project `ptm_note`.

## 7. Verification & Anti-Rationalization Checks

When verifying UI/UX work, check the actual rendered behavior, key interactive states, keyboard focus, and light/dark contrast—and explicitly report anything you could not visually inspect.

| Excuse | Reality |
|---|---|
| *"The happy path renders fine; I can skip empty/error/long-text states."* | Real users live in empty, failing, and messy-data states—that is where trust is won or lost. |
| *"I'll just put every control in one toolbar/form so it's accessible."* | Flat clutter buries the primary task. Prioritize hierarchy and progressive disclosure. |
| *"It's an internal/dev tool, so rough UI and raw error strings are fine."* | Internal tools are used every day; friction compounds into hours of wasted attention. |
| *"I'll use generic cards/badges everywhere to make it look designed."* | Default templates create noise. Match the project's system and remove anything without signal. |
| *"Keyboard navigation and ARIA labels can wait until later."* | Adding semantics after the fact costs twice as much and rarely happens. Build them in from the start. |
