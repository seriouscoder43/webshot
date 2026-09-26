{
  pkgs,
  inputs,
}: let
  lib = pkgs.lib;
  pgmigrate = import ./pkg/pgmigrate.nix {
    inherit pkgs;
    src = inputs.pgmigrateSrc;
  };
  fontconfig = pkgs.makeFontsConf {fontDirectories = [pkgs.dejavu_fonts pkgs.liberation_ttf];};
  browserClosure = pkgs.closureInfo {rootPaths = [pkgs.ungoogled-chromium fontconfig];};
  assets = pkgs.runCommand "webshot-assets" {} ''
    mkdir -p $out/web_ui/vendor/replaywebpage $out/rapidoc $out/sql
    cp -r ${../web_ui}/. $out/web_ui/
    cp -r ${../schema} $out/schema
    cp -r ${../nginx} $out/nginx
    cp -r ${../sql/schema} $out/sql/schema
    cp ${inputs.htmxSrc}/dist/htmx.min.js $out/web_ui/vendor/
    cp ${inputs.htmxJsonEncSrc}/dist/json-enc.min.js $out/web_ui/vendor/
    cp ${inputs.htmxClientSideTemplatesSrc}/dist/client-side-templates.min.js $out/web_ui/vendor/
    cp ${inputs.htmxResponseTargetsSrc}/dist/response-targets.min.js $out/web_ui/vendor/
    cp ${inputs.nunjucksSrc}/browser/nunjucks.min.js $out/web_ui/vendor/
    cp ${inputs.replaywebpageSrc}/{index.html,ui.js,sw.js} $out/web_ui/vendor/replaywebpage/
    cp ${inputs.rapidocSrc}/dist/rapidoc-min.js $out/rapidoc/
  '';
  webshot = pkgs.buildGo127Module {
    pname = "webshot";
    version = "0.1.0";
    src = lib.cleanSourceWith {
      src = ../.;
      filter = path: type: let
        rel = lib.removePrefix (toString ../. + "/") (toString path);
        top = builtins.head (lib.splitString "/" rel);
      in
        builtins.elem top ["cmd" "internal" "go.mod" "go.sum" "sql"];
    };
    vendorHash = "sha256-xXh0xHrwKyJQY9pbWBtaHrrygsphz9z29dyvi2K3azM=";
    subPackages = ["cmd/webshotd" "cmd/webshot-runtime" "cmd/webshot-browser-helper"];
    env.CGO_ENABLED = "0";
    tags = ["netgo" "osusergo"];
    ldflags = ["-s" "-w"];
    passthru = {inherit pgmigrate;};
    nativeBuildInputs = [pkgs.binutils];
    postInstall = ''
      for bin in $out/bin/*; do
        if readelf -l "$bin" | grep -q INTERP || readelf -d "$bin" | grep -q NEEDED; then
          echo "dynamic dependency in $bin" >&2
          exit 1
        fi
      done
      mkdir -p $out/share/webshot
      ln -s ${assets} $out/share/webshot/assets
      ln -s ${browserClosure}/store-paths $out/share/webshot/browser-closure
      ln -s ${fontconfig} $out/share/webshot/fonts.conf
    '';
    meta = {
      platforms = lib.platforms.linux;
      mainProgram = "webshotd";
    };
  };
in {
  inherit pgmigrate assets browserClosure fontconfig webshot;
  runtimePackages = with pkgs; [postgresql_18 seaweedfs nginx s6 bubblewrap ungoogled-chromium nss.tools bash coreutils] ++ [pgmigrate];
}
