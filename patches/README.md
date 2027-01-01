# Responsive images in replay

A page captured at one display density may request a different image on
replay. Chromium only downloaded the candidate it selected during capture.
Webshot keeps the original HTML in the archive. A patch to the service
worker in ReplayWeb.page selects a saved image before the browser parses
the page.

`replaywebpage-use-archived-responsive-images.patch` builds a lookup of
successful image responses from the archive index. It prefers a saved `src`,
then the first saved candidate from `picture` or `srcset`. It also rewrites
responsive preloads. Wombat uses the same lookup when scripts set image
sources. If no candidate was saved, ordinary replay handling applies.

## Upgrade ReplayWeb.page

Run `devenv tasks run proj:update` from the repository root. The task
updates all devenv inputs and pairs the ReplayWeb.page release with the
exact wabac.js version in that release's `yarn.lock`. It uses
`yarn-berry-fetcher` from the updated nixpkgs to compute the missing
package hashes and offline cache hash from the worker's own `yarn.lock`.
Review those hashes and the worker commit in `nondevenv.lock`.

Nix applies the patch after Yarn installs Wombat and runs the image
selection tests during the build. If the patch fails, review it against
the new wabac.js and its locked Wombat version, adjust it and rerun
`proj:update`. Test the packaged replay at a higher pixel density than
the original capture.

```sh
devenv tasks run proj:devUp
devenv tasks run proj:devTest
```

Retire the patch once the upstream service worker passes the same replay
checks.
