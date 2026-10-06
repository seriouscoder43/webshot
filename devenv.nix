{
  pkgs,
  inputs,
  config,
  ...
}: let
  lib = pkgs.lib;
  pgmigrate = let
    pyPkgs = pkgs.python3Packages;
  in
    pyPkgs.buildPythonApplication {
      name = "pgmigrate";

      # Use the modern pyproject-based builder interface.
      pyproject = true;
      "build-system" = with pyPkgs; [setuptools wheel];

      src = inputs.pgmigrateSrc;

      # Translate setup.py install_requires to Nix deps.
      # Upstream only requires `future` on Python 2; we target Python 3,
      # so it is intentionally omitted here to avoid version conflicts.
      propagatedBuildInputs = with pyPkgs; [
        sqlparse
        psycopg2
        pyyaml
      ];

      # Tests expect a running PostgreSQL instance; disable in build.
      doCheck = false;
    };
  fontconfig = pkgs.makeFontsConf {fontDirectories = [pkgs.dejavu_fonts pkgs.liberation_ttf];};
  assets = pkgs.runCommand "webshot-assets" {} ''
    mkdir -p $out/web_ui/vendor/replaywebpage $out/rapidoc $out/sql
    cp -r ${./web_ui}/. $out/web_ui/
    cp -r ${./schema} $out/schema
    cp -r ${./sql/schema} $out/sql/schema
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
      src = ./.;
      filter = path: type: let
        rel = lib.removePrefix (toString ./. + "/") (toString path);
        top = builtins.head (lib.splitString "/" rel);
      in
        builtins.elem top ["cmd" "internal" "go.mod" "go.sum" "sql"];
    };
    vendorHash = "sha256-Z6XtztyhqfXmvgmqnWxIu62Yv3kQ0RakWlnT2G8vraI=";
    subPackages = ["cmd/webshotd" "cmd/captured" "cmd/egressd" "cmd/replayprobe" "cmd/verify-isolation"];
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
    '';
    meta = {
      platforms = lib.platforms.linux;
      mainProgram = "webshotd";
    };
  };
  go = {inherit pgmigrate assets fontconfig webshot;};
  images = import ./packaging/images.nix {inherit pkgs go;};
  task = exec: {
    cwd = config.devenv.root;
    inherit exec;
  };
  modeTasks = mode: {
    "proj:${mode}Build" = task "scripts/build-images.sh";
    "proj:${mode}Up" = task "scripts/kube.sh ${mode} up";
    "proj:${mode}Down" = task "scripts/kube.sh ${mode} down";
    "proj:${mode}Status" = (task "scripts/kube.sh ${mode} status") // {showOutput = true;};
    "proj:${mode}Logs" = (task "scripts/kube.sh ${mode} logs") // {showOutput = true;};
    "proj:${mode}DbMigrate" = task "scripts/kube.sh ${mode} migrate";
  };
in {
  outputs = {
    inherit webshot;
    packaging = {inherit pgmigrate assets;} // images;
  };
  packages = with pkgs;
    [
      go_1_27
      gopls
      gcc
      binutils
      (python3.withPackages (p: [p.pyyaml]))
      postgresql_18
      seaweedfs
      nginx
      ungoogled-chromium
      nss.tools
      kubectl
      kind
      kubernetes-helm
      helmfile
      openssl
      jq
      bash
      coreutils
    ]
    ++ [pgmigrate];
  env.CGO_ENABLED = "0";
  tasks =
    modeTasks "dev"
    // modeTasks "prod"
    // {
      "proj:check" = task ''
        set -euo pipefail
        test -z "$(gofmt -l cmd internal integration sql/embed.go)"
        python3 scripts/check-deployment.py
        go vet ./...
        CGO_ENABLED=1 go test -race ./...
      '';
      "proj:generate" = task "go generate ./internal/api";
      "proj:devTest" = task "scripts/test.sh";
      "proj:devTestFailFast" = task "scripts/test.sh -failfast";
    };
  cachix.enable = true;
  treefmt = {
    enable = true;
    config = {
      programs = {
        alejandra.enable = true;
        gofmt.enable = true;
        sqlfluff.enable = true;
        yamlfmt.enable = true;
      };
      settings.global.excludes = ["build/**" ".devenv/**" "**/*.gen.go" "deploy/charts/**/templates/**" "deploy/charts/**/files/**"];
    };
  };
  git-hooks.hooks = {
    treefmt.enable = true;
    shellcheck = {
      enable = true;
      args = ["-x"];
    };
  };
}
