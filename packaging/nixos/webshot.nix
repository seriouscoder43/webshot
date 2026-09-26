{
  config,
  lib,
  pkgs,
  ...
}: let
  cfg = config.services.webshot;
  configVarsFormat = pkgs.formats.toml {};
  optionalValue = name: value:
    lib.optionalAttrs (value != null) {
      ${name} = value;
    };
  unitName = "webshot";
  unitFile = "${unitName}.service";
  configVars =
    {
      state_dir = "/var/lib/webshot/webshotd";
      assets_dir = "${pkg}/share/webshot/assets";
      browser_binary = "${pkgs.ungoogled-chromium}/bin/chromium";
      browser_helper = "${pkg}/bin/webshot-browser-helper";
      browser_closure_file = "${pkg}/share/webshot/browser-closure";
      browser_fontconfig = "${pkg}/share/webshot/fonts.conf";
      tracing_enabled = cfg.tracing.enable;
      tracing_endpoint = cfg.tracing.endpoint;
      tracing_sample_ratio = cfg.tracing.sampleRatio;
    }
    // lib.optionalAttrs (cfg.pgMode == "local") {
      pg_capture_meta_db_dsn = "postgresql://postgres@127.0.0.1:5432/webshot_capture_meta_db";
      pg_shared_state_db_dsn = "postgresql://postgres@127.0.0.1:5432/webshot_shared_state_db";
    }
    // optionalValue "pg_mode" cfg.pgMode
    // optionalValue "s3_mode" cfg.s3Mode
    // optionalValue "s3_bucket" cfg.s3Bucket
    // optionalValue "public_base_url" cfg.publicBaseUrl
    // lib.optionalAttrs (cfg.secdistPath != null) {
      secdist_path = "/run/credentials/${unitFile}/secdist.json";
    }
    // optionalValue "allowlist_only" cfg.allowlistOnly
    // optionalValue "https_only" cfg.httpsOnly
    // lib.optionalAttrs (cfg.pgMode == "external") (
      optionalValue "pg_capture_meta_db_dsn" cfg.pgCaptureMetaDbDsn
      // optionalValue "pg_shared_state_db_dsn" cfg.pgSharedStateDbDsn
    )
    // lib.optionalAttrs (cfg.s3Mode == "external") (
      optionalValue "s3_endpoint" cfg.s3Endpoint
      // optionalValue "s3_region" cfg.s3Region
      // optionalValue "s3_use_sts" cfg.s3UseSts
    )
    // lib.optionalAttrs (cfg.s3Mode == "external" && cfg.s3UseSts == true) (
      optionalValue "s3_credentials_endpoint" cfg.s3CredentialsEndpoint
    );

  ncfg = cfg.nginx;
  storagePrefix = "/webshot/";
  proto =
    if ncfg.forceSSL
    then "https"
    else "http";
  rateLimitZone =
    lib.optionalString ncfg.rateLimit.enable
    "limit_req_zone $binary_remote_addr zone=webshot:10m rate=${ncfg.rateLimit.rate};";
  rateLimitDirective =
    lib.optionalString ncfg.rateLimit.enable
    "limit_req zone=webshot burst=${toString ncfg.rateLimit.burst} nodelay;";

  pkg = cfg.package;
in {
  options.services.webshot = {
    enable = lib.mkEnableOption "webshot";

    tracing = {
      enable = lib.mkEnableOption "OTLP/HTTP tracing";
      endpoint = lib.mkOption {
        type = lib.types.str;
        default = "http://127.0.0.1:4318/v1/traces";
        description = "Full HTTP(S) collector URL, including the traces path.";
      };
      sampleRatio = lib.mkOption {
        type = lib.types.numbers.between 0.0 1.0;
        default = 1.0;
        description = "Sampling probability for root traces; parent decisions are preserved.";
      };
    };

    # PostgreSQL data ownership requires a stable numeric user across restarts.
    user = lib.mkOption {
      type = lib.types.str;
      default = "webshot";
      description = "System user account used to run the webshot systemd service.";
    };

    group = lib.mkOption {
      type = lib.types.str;
      default = "webshot";
      description = "System group used to run the webshot systemd service.";
    };

    package = lib.mkOption {
      type = lib.types.nullOr lib.types.package;
      default = null;
      description = ''
        The package containing the Go service and runtime controller.
      '';
    };

    pgMode = lib.mkOption {
      type = lib.types.enum ["local" "external"];
      default = "local";
      description = "Whether webshot manages PostgreSQL locally or connects to an external PostgreSQL.";
    };

    pgCaptureMetaDbDsn = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      description = "External PostgreSQL DSN for the capture metadata database.";
    };

    pgSharedStateDbDsn = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      description = "External PostgreSQL DSN for the shared state database.";
    };

    s3Mode = lib.mkOption {
      type = lib.types.enum ["local" "external"];
      default = "local";
      description = "Whether webshot stores captures in local SeaweedFS or external S3.";
    };

    s3Bucket = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      description = "S3 bucket name used for capture objects.";
    };

    s3Endpoint = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      description = "External S3 endpoint URL.";
    };

    s3Region = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      description = "External S3 region.";
    };

    s3UseSts = lib.mkOption {
      type = lib.types.nullOr lib.types.bool;
      default = null;
      description = "Whether to fetch temporary S3 credentials from STS in external S3 mode.";
    };

    s3CredentialsEndpoint = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      description = "STS endpoint used when s3UseSts is enabled.";
    };

    publicBaseUrl = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      description = "Externally visible base URL used to build direct capture storage URLs.";
    };

    secdistPath = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      description = "Path to the webshotd secdist JSON file.";
    };

    seaweedfsS3ConfigPath = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      description = "Path to the SeaweedFS S3 config JSON file; required when s3Mode is local.";
    };

    allowlistOnly = lib.mkOption {
      type = lib.types.nullOr lib.types.bool;
      default = null;
      description = "Whether captures are restricted to allowlisted links.";
    };

    httpsOnly = lib.mkOption {
      type = lib.types.nullOr lib.types.bool;
      default = null;
      description = "Whether capture links must use HTTPS.";
    };

    nginx = lib.mkOption {
      type = lib.types.submodule {
        options = {
          hostName = lib.mkOption {
            type = lib.types.nullOr lib.types.str;
            default = null;
            description = "Hostname for the managed Nginx virtual host.";
          };
          enableACME = lib.mkOption {
            type = lib.types.bool;
            default = true;
            description = "Whether to enable ACME, Let's Encrypt, for the managed vhost.";
          };
          forceSSL = lib.mkOption {
            type = lib.types.bool;
            default = true;
            description = "Whether to force SSL, HTTP to HTTPS redirect, on the managed vhost.";
          };
          openFirewall = lib.mkOption {
            type = lib.types.bool;
            default = true;
            description = "Whether to open firewall ports for the managed Nginx; 80 always, 443 when enableACME or forceSSL is enabled.";
          };
          rateLimit = lib.mkOption {
            type = lib.types.submodule {
              options = {
                enable = lib.mkOption {
                  type = lib.types.bool;
                  default = true;
                  description = "Whether to enable rate limiting on the managed vhost.";
                };
                rate = lib.mkOption {
                  type = lib.types.str;
                  default = "1r/s";
                  description = "Rate limit for all proxied endpoints.";
                };
                burst = lib.mkOption {
                  type = lib.types.ints.unsigned;
                  default = 15;
                  description = "Burst allowance for the rate limit.";
                };
              };
            };
            default = {};
            description = "Rate limiting configuration for the managed vhost.";
          };
        };
      };
      default = {};
      description = "Managed Nginx configuration.";
    };
  };

  config = lib.mkIf cfg.enable {
    assertions = [
      {
        assertion = pkg != null;
        message = "services.webshot.package is required.";
      }
      {
        assertion = ncfg.hostName != null;
        message = "services.webshot.nginx.hostName is required when services.webshot.enable is true.";
      }
      {
        assertion = cfg.secdistPath != null && (cfg.s3Mode != "local" || cfg.seaweedfsS3ConfigPath != null);
        message = "Webshot requires secdistPath and, for local S3, seaweedfsS3ConfigPath.";
      }
    ];

    users.groups = lib.mkIf (pkg != null) {
      ${cfg.group} = {};
    };
    users.users = lib.mkIf (pkg != null) {
      ${cfg.user} = {
        isSystemUser = true;
        group = cfg.group;
      };
    };

    environment.etc."webshot/config.toml".source =
      configVarsFormat.generate "webshot-config.toml" configVars;

    systemd.services.${unitName} = lib.mkIf (pkg != null) {
      wantedBy = ["multi-user.target"];
      after = ["network-online.target"];
      wants = ["network-online.target"];
      path = [pkgs.postgresql_18 pkgs.seaweedfs pkgs.nginx pkgs.s6 pkgs.bubblewrap pkgs.bash pkgs.coreutils pkg.pgmigrate];
      serviceConfig = {
        Type = "oneshot";
        RemainAfterExit = true;
        Delegate = "cpu memory";
        DelegateSubgroup = "supervisor";
        StateDirectory = "webshot";
        TimeoutStartSec = 120;
        TimeoutStopSec = 75;
        ExecStart =
          "${pkg}/bin/webshot-runtime up --config /etc/webshot/config.toml --state /var/lib/webshot --binary ${pkg}/bin/webshotd"
          + lib.optionalString (cfg.s3Mode == "local") " --s3-config /run/credentials/webshot.service/seaweedfs_s3_config.json";
        ExecStop = "${pkg}/bin/webshot-runtime down --state /var/lib/webshot";
        DynamicUser = lib.mkForce false;
        User = cfg.user;
        Group = cfg.group;
        RuntimeDirectory = "webshot";

        LoadCredential =
          lib.optional (cfg.secdistPath != null) "secdist.json:${cfg.secdistPath}"
          ++ lib.optional (cfg.s3Mode == "local" && cfg.seaweedfsS3ConfigPath != null)
          "seaweedfs_s3_config.json:${cfg.seaweedfsS3ConfigPath}";
      };
    };

    services.nginx = {
      enable = true;
      recommendedProxySettings = lib.mkDefault true;
      commonHttpConfig = rateLimitZone;
      virtualHosts =
        if ncfg.hostName == null
        then {}
        else {
          ${ncfg.hostName} = {
            enableACME = ncfg.enableACME;
            forceSSL = ncfg.forceSSL;
            extraConfig = ''
              # Convert nginx-generated rate limit responses into the JSON error envelope
              # expected by the web UI client-side templates.
              error_page 429 = @webshot_rate_limited_429;
              error_page 503 = @webshot_rate_limited_503;

              location @webshot_rate_limited_429 {
                internal;
                default_type application/json;
                return 429 '{"error":{"message":"client IP rate limited"}}';
              }

              location @webshot_rate_limited_503 {
                internal;
                default_type application/json;
                return 503 '{"error":{"message":"client IP rate limited"}}';
              }
            '';
            locations =
              {
                "= /v1/capture" = {
                  proxyPass = "http://127.0.0.1:8080";
                  extraConfig = rateLimitDirective;
                };
                "/" = {
                  proxyPass = "http://127.0.0.1:8080";
                  extraConfig = rateLimitDirective;
                };
              }
              // lib.optionalAttrs (cfg.s3Mode == "local") {
                "^~ ${storagePrefix}" = {
                  proxyPass = "http://127.0.0.1:8333";
                  extraConfig = rateLimitDirective;
                };
              };
          };
        };
    };

    networking.firewall.allowedTCPPorts = lib.mkIf ncfg.openFirewall (
      [80] ++ lib.optional (ncfg.enableACME || ncfg.forceSSL) 443
    );

    services.webshot.publicBaseUrl =
      lib.mkIf (cfg.s3Mode == "local" && ncfg.hostName != null)
      (lib.mkDefault "${proto}://${ncfg.hostName}${storagePrefix}");
  };
}
