{
  pkgs,
  go,
}: let
  binary = name:
    pkgs.runCommand "${name}-root" {} ''
      mkdir -p $out/bin
      cp ${go.webshot}/bin/${name} $out/bin/${name}
    '';
  image = name: extra:
    pkgs.dockerTools.buildLayeredImage {
      name = "webshot/${name}";
      tag = "local";
      contents = [(binary name) pkgs.cacert] ++ extra;
      config = {
        Entrypoint = ["/bin/${name}"];
        User = "1000:1000";
        WorkingDir = "/work";
        Env = ["PATH=/bin" "HOME=/work" "FONTCONFIG_FILE=${go.fontconfig}"];
      };
    };
  chromium = pkgs.buildEnv {
    name = "capture-browser-root";
    paths = [pkgs.ungoogled-chromium pkgs.nss.tools];
    pathsToLink = ["/bin"];
  };
  fonts = pkgs.runCommand "capture-fonts" {} ''
    mkdir -p $out/etc/fonts
    ln -s ${go.fontconfig} $out/etc/fonts/fonts.conf
  '';
  assets = pkgs.runCommand "webshot-assets-root" {} ''
    mkdir -p $out/share
    ln -s ${go.assets} $out/share/webshot
  '';
  passwd = pkgs.runCommand "webshot-passwd" {} ''
    mkdir -p $out/etc
    echo 'webshot:x:1000:1000:Webshot:/work:/bin/false' > $out/etc/passwd
    echo 'webshot:x:1000:' > $out/etc/group
  '';
  infra = name: contents: entrypoint:
    pkgs.dockerTools.buildLayeredImage {
      name = "webshot/${name}";
      tag = "local";
      contents = contents ++ [passwd pkgs.cacert pkgs.dockerTools.binSh];
      config = {
        Entrypoint = entrypoint;
        User = "1000:1000";
        Env = ["PATH=${pkgs.lib.makeBinPath (contents ++ [pkgs.coreutils])}" "HOME=/work"];
      };
    };
  postgresStart = pkgs.writeShellScript "postgres-start" ''
    set -euo pipefail
    if [ ! -f /data/pg/PG_VERSION ]; then
      ${pkgs.postgresql_18}/bin/initdb -D /data/pg --username=postgres --auth=trust --encoding=UTF8 --locale=C
      printf 'host all all all trust\n' >> /data/pg/pg_hba.conf
    fi
    exec ${pkgs.postgresql_18}/bin/postgres -D /data/pg -h 0.0.0.0 -k /tmp
  '';
in {
  verifyImage = image "verify-isolation" [];
  webshotdImage = image "webshotd" [assets];
  capturedImage = image "captured" [chromium fonts];
  replayprobeImage = image "replayprobe" [chromium fonts];
  egressdImage = image "egressd" [];
  postgresImage = infra "postgres" [pkgs.postgresql_18] [postgresStart];
  seaweedfsImage = infra "seaweedfs" [pkgs.seaweedfs] ["${pkgs.seaweedfs}/bin/weed"];
  fixturesImage = infra "fixtures" [pkgs.nginx assets] ["${pkgs.nginx}/bin/nginx" "-c" "/fixtures/nginx.conf" "-g" "daemon off; pid /tmp/nginx.pid;"];
  migrateImage = infra "migrate" [go.pgmigrate pkgs.postgresql_18 pkgs.python3 assets] ["${pkgs.python3}/bin/python3" "/initialization/migrate.py"];
}
