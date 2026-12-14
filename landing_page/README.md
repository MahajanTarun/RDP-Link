# Landing page

A static site: no build step, no framework, no third-party requests by default.

Preview it:

```sh
cd landing_page && python3 -m http.server 8000
```

## Publishing

Every change to this folder on `main` is published to
<https://mahajantarun.github.io/Remote-Setu/> by `.github/workflows/pages.yml`.

## Google Analytics

1. In Google Analytics, create a GA4 property and a Web data stream.
2. Put its Measurement ID (`G-...`) in `assets/config.js`.

With no ID, analytics is off. With an ID, visitors are asked first and nothing
is sent unless they press Allow. Advertising features stay off.

| Event | When | Details |
| --- | --- | --- |
| `download_click` | A download button | `file`, `os` |
| `github_click` | A link to GitHub | `place` |
| `cta_click` | The main button | `place` |
| `demo_tab`, `demo_play` | Choosing or watching a clip | `clip` |
| `os_select`, `network_tab` | Choosing a tab | `os`, `mode` |
| `faq_open` | Opening a question | `question` |
| `upi_click`, `upi_copy` | The coffee section | none |

Mark `download_click` as a key event in Analytics to measure conversions.

## Search engines

The title, description, share image, sitemap and structured data use
`https://mahajantarun.github.io/Remote-Setu/`. If the site moves, replace that
address in `index.html`, `robots.txt` and `sitemap.xml`. After publishing, add
the site to Google Search Console and submit `sitemap.xml`. On a GitHub project
address crawlers do not read `robots.txt`, so submitting the sitemap matters.

## Media

The clips show the real app controlling a throwaway Linux desktop in a
container. A mouse pointer was drawn on top, and playback is 1.2x speed.
The Inter typeface is under the SIL Open Font License
(`assets/fonts/LICENSE-Inter.txt`).
