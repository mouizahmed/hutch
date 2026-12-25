# Hutch website

The homepage at https://usehutch.dev, built with Astro. The page is `src/pages/index.astro`; the constellation animation is `src/components/GlyphDither.astro`.

```sh
npm install
npm run dev      # preview at http://localhost:4321
npm run build    # static site in dist/
npm run check    # build, then check its links
npm run deploy   # check, then deploy to https://usehutch.dev (Cloudflare login required)
```

## Docs

The guides are the Markdown in [`docs/`](../docs), published by Mintlify at https://docs.usehutch.dev when `main` changes. `public/_redirects` sends the old `/docs/` addresses there.

- The sidebar and theme are in `docs/docs.json`, and the console's look in `docs/style.css`. A new guide or release note needs an entry in the sidebar.
- A page's title and description are in its frontmatter; the page has no `# heading` of its own. Links between guides are relative (`install.md#the-machine`), so they work on GitHub too.
- Preview with `npx mint@4.3.206 dev` in `docs/`. CI checks the pages and their links.

## Hosting

Cloudflare Workers Static Assets serves `dist/` at `https://usehutch.dev`, configured in `wrangler.jsonc`. The site is static; it needs no server adapter or database.

The `deploy site` GitHub Actions workflow builds, checks links, and deploys pushes to `main` that change `site/`, `docs/assets/`, or its workflow.

For CI, set the repository secret `CLOUDFLARE_API_TOKEN` to a Cloudflare Workers deployment token scoped to the hosting account and `usehutch.dev`. The account ID is public and is set in `wrangler.jsonc`. Local deployments use `npx wrangler login`, followed by `npm run deploy` from `site/`. Cloudflare documents the [CI token setup](https://developers.cloudflare.com/workers/ci-cd/external-cicd/github-actions/#1-authentication).

## Dependency audit

`npm audit` reports four moderate package findings through Astro's optional SVG optimizer. SVGO 4.1.0 depends on `css-what` 7 and on `css-select` 6, which also uses `css-what` 7. The fixes for the three parser advisories are in `css-what` 8.1.0, outside both dependency ranges. Update Astro when its optimizer supports the fixed parser version and rerun the full audit. [CSS injection](https://github.com/advisories/GHSA-4x64-245j-54h4), [parser stack exhaustion](https://github.com/advisories/GHSA-2xp8-p559-r942), [serializer stack exhaustion](https://github.com/advisories/GHSA-9j36-46c5-8qff).

The site uses Astro's static build with SVG optimization disabled. Its image component processes a repository PNG at build time, and Cloudflare serves the generated assets without an Astro server. The vulnerable parser is therefore outside the site's build and request paths.

## Header artwork

The visual reference is `brand/reference-dithered.png`. To regenerate the shared README header, install Firefox and run:

```sh
npm run banner
```

This builds the site and writes `docs/assets/hutch-header.svg`. An optional output path and animation time can be passed to `python3 brand/make-header.py`. The generated header lives in `docs/assets/` so the site and repository share one copy.
