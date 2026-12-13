# Example tasks — e-commerce

Sensitivity note for both examples: publishing listings, changing prices or
stock, issuing refunds/discounts, messaging customers in the owner's name,
and any payment or subscription are sensitive actions (skill section 6) and
wait for recorded owner approval. Prepared listing content and audit
findings are the deliverable until that approval exists. Customer personal
or payment data never travels over the bridge; work from aggregates and
product data the owner supplied in the brief. Prices, offers, and stock
claims come only from the owner-supplied source — never invent them.

## 1. Product-listing batch, prepared for approval (normal)

```text
Title: Prepare {{N}} listings for {{STORE}} — {{CATEGORY}}
Goal: {{N}} complete, publish-ready listings the owner can approve as one
  batch, with no invented prices, features, or stock claims.
Scope of work:
  - Source data only from {{PRODUCT_DATA_SOURCE}} (names, prices, variants,
    stock, photos). Flag every missing or contradictory field instead of
    guessing it.
  - Per listing: title, description, bullet features, variant table,
    category/tags, and photo order; enhance supplied photos (crop,
    colour/clarity) without changing what the product looks like.
  - Match the store's existing listing style and language: {{STYLE_NOTES}}.
  - Do not publish, change prices/stock, or contact suppliers/customers.
Deliverable: the listing batch as a structured file (bridge file transfer
  or reference + SHA-256), a missing-data list, and open risks.
Sensitivity: normal for preparation. Side-effect class: repeatable.
  Publishing the batch or changing live prices/stock is a separate
  sensitive, never-auto-retry step at the owner gate.
Review: one reviewer spot-checks prices/variants against the source data.
```

## 2. Store audit with a priced fix list (large)

```text
Title: Audit {{STORE}} — conversion and catalogue health
Goal: A ranked fix list with evidence and a price/effort estimate per item,
  so the owner can approve spend item by item.
Scope of work:
  - Read-only: catalogue completeness (missing photos/descriptions/variants),
    price/stock inconsistencies against {{SOURCE_OF_TRUTH}}, checkout and
    shipping-policy clarity, search/filter behaviour, page speed basics.
  - Evidence per finding: product/page, what is wrong, how it was checked.
  - Rank by expected effect on sales; separate free fixes from paid work,
    and name any paid tool/subscription a fix would need — buying it waits
    for owner approval.
  - No live changes, customer messages, refunds, or discount codes.
Deliverable: the audit report with the ranked, priced fix list and open
  risks.
Sensitivity: large (two reviewers). Side-effect class: repeatable.
  Executing fixes on the live store is a separate sensitive task; money
  items wait at the owner gate with the exact amount named.
Review: two reviewers; one checks evidence, one checks the pricing/ranking.
```
