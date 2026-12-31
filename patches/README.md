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

1. Find the exact wabac.js version in `yarn.lock` for the new ReplayWeb.page
   release. Update `replaywebpageSrc` and `wabacSrc` in `devenv.yaml`.
   From the repository root, run `devenv update replaywebpageSrc` and
   `devenv update wabacSrc`.
2. Regenerate `patches/wabac-yarn-hashes.json` with the pinned nixpkgs
   `yarn-berry_4.yarn-berry-fetcher`. Run `yarn-berry-fetcher missing-hashes`
   on the `yarn.lock` from wabac.js.
3. In `devenv.nix`, set the `offlineCache` hash for `replayWorker` to
   `lib.fakeHash`. Build the assets and replace it with the reported hash.
4. Review the patch against wabac.js and its locked Wombat dependency.
   Nix applies the patch after Yarn installs Wombat. Rebuild to run the
   image selection tests, then test the packaged ReplayWeb.page build at
   a higher pixel density than the original capture.

```sh
nix-build deploy/build.nix -A packaging.assets --no-out-link
devenv tasks run proj:devUp
devenv tasks run proj:devTest
```

Retire the patch once the upstream service worker passes the same replay
checks.
