{
  config,
  lib,
  pkgs,
  ...
}: let
  cfg = config.services.mendarr;
  settingsFormat = pkgs.formats.toml {};

  configFile = settingsFormat.generate "mendarr.toml" ({
    server =
      {
        addr = cfg.addr;
        base_url = cfg.baseURL;
      }
      // lib.optionalAttrs (cfg.publicURL != null) {public_url = cfg.publicURL;};
    db = {
      path = "/var/lib/mendarr/mendarr.db";
    };
    discord = {
      guild_id = cfg.discord.guildID;
      owner_id = cfg.discord.ownerID;
      report_channel = cfg.discord.reportChannel;
    };
    llm = {
      base_url = cfg.llm.baseURL;
      model = cfg.llm.model;
    };
    decypharr = {
      url = cfg.decypharr.url;
    };
    jellyfin = {
      url = cfg.jellyfin.url;
    };
    sonarr = {
      url = cfg.sonarr.url;
    };
    radarr = {
      url = cfg.radarr.url;
    };
    loki = {
      url = cfg.loki.url;
    };
    mendarr_agent = {
      url = cfg.agent.url;
    };
    seerr = {
      url = cfg.seerr.url;
    };
    bazarr = {
      url = cfg.bazarr.url;
    };
  } // lib.optionalAttrs (cfg.controlLlm.model != "") {
    control_llm = {
      base_url = cfg.controlLlm.baseURL;
      model = cfg.controlLlm.model;
    };
  });
in {
  options.services.mendarr = {
    enable = lib.mkEnableOption "mendarr self-healing media stack manager";

    package = lib.mkPackageOption pkgs "mendarr" {};

    addr = lib.mkOption {
      type = lib.types.str;
      default = ":8080";
      description = "Listen address for the HTTP server.";
    };

    baseURL = lib.mkOption {
      type = lib.types.str;
      default = "/media";
      description = "URL base path for the dashboard.";
    };

    publicURL = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      description = "Absolute external URL of the dashboard, including the base path, for links in Discord.";
    };

    environmentFile = lib.mkOption {
      type = lib.types.nullOr lib.types.path;
      default = null;
      description = ''
        Path to a file containing secret environment variables loaded by systemd.
        Expected variables:
          MENDARR_DISCORD_TOKEN
          MENDARR_LLM_API_KEY
          MENDARR_DECYPHARR_API_TOKEN
          MENDARR_JELLYFIN_API_KEY
          MENDARR_SONARR_API_KEY
          MENDARR_RADARR_API_KEY
          MENDARR_AGENT_API_KEY
          MENDARR_CONTROL_LLM_API_KEY  # optional
          MENDARR_SEERR_API_KEY  # optional, with seerr.url
          MENDARR_SEERR_WEBHOOK_SECRET  # /ingest/seerr returns 503 without it
          MENDARR_SONARR_WEBHOOK_SECRET  # /ingest/sonarr returns 503 without it
          MENDARR_RADARR_WEBHOOK_SECRET  # optional, /ingest/radarr returns 503 without it
          MENDARR_BAZARR_API_KEY  # optional, with bazarr.url
          MENDARR_BAZARR_WEBHOOK_SECRET  # /ingest/bazarr returns 503 without it

        With sops-nix, set this to config.sops.secrets."mendarr-env".path.
      '';
    };

    discord = {
      guildID = lib.mkOption {
        type = lib.types.str;
        description = "Discord guild (server) ID where /report is registered.";
      };
      ownerID = lib.mkOption {
        type = lib.types.str;
        description = "Discord user ID to DM for escalations and approvals.";
      };
      reportChannel = lib.mkOption {
        type = lib.types.str;
        default = "";
        description = "Optional channel ID for report confirmations.";
      };
    };

    llm = {
      baseURL = lib.mkOption {
        type = lib.types.str;
        default = "https://openrouter.ai/api/v1";
        description = "OpenAI-compatible API base URL.";
      };
      model = lib.mkOption {
        type = lib.types.str;
        description = "Model name to pass to the LLM API (e.g. \"anthropic/claude-opus-4-8\" on OpenRouter).";
      };
    };

    controlLlm = {
      baseURL = lib.mkOption {
        type = lib.types.str;
        default = "";
        description = "Base URL for the control reviewer LLM. Defaults to llm.baseURL if empty.";
      };
      model = lib.mkOption {
        type = lib.types.str;
        default = "";
        description = "Model for the control reviewer. Empty string disables the control pass.";
      };
    };

    decypharr = {
      url = lib.mkOption {
        type = lib.types.str;
        description = "Base URL of the decypharr HTTP API.";
        example = "http://10.0.0.2:8282";
      };
    };

    jellyfin = {
      url = lib.mkOption {
        type = lib.types.str;
        description = "Base URL of the Jellyfin server.";
        example = "http://10.0.0.2:8096";
      };
    };

    sonarr = {
      url = lib.mkOption {
        type = lib.types.str;
        description = "Base URL of the Sonarr server.";
        example = "http://10.0.0.2:8989";
      };
    };

    radarr = {
      url = lib.mkOption {
        type = lib.types.str;
        description = "Base URL of the Radarr server.";
        example = "http://10.0.0.2:7878";
      };
    };

    loki = {
      url = lib.mkOption {
        type = lib.types.str;
        description = "Base URL of the Loki server.";
        example = "https://10.10.0.2:3101";
      };
      tlsCert = lib.mkOption {
        type = lib.types.str;
        default = "";
        description = "Path to PEM client certificate for mTLS against Loki. Set to a sops secret path.";
      };
      tlsKey = lib.mkOption {
        type = lib.types.str;
        default = "";
        description = "Path to PEM client key for mTLS against Loki. Set to a sops secret path.";
      };
    };

    agent = {
      url = lib.mkOption {
        type = lib.types.str;
        description = "Base URL of the mendarr-agent sidecar on minz-media-0.";
        example = "http://10.100.0.2:9191";
      };
    };

    seerr = {
      url = lib.mkOption {
        type = lib.types.str;
        default = "";
        description = "Base URL of Seerr, for commenting on and resolving reported issues. Empty disables it.";
        example = "https://10.10.0.7:5055";
      };
    };

    bazarr = {
      url = lib.mkOption {
        type = lib.types.str;
        default = "";
        description = "Base URL of Bazarr, ending in its base path, for subtitle searches. Empty disables it.";
        example = "https://10.10.0.2/bazarr";
      };
    };
  };

  config = lib.mkIf cfg.enable {
    systemd.services.mendarr = {
      description = "mendarr self-healing media stack manager";
      wantedBy = ["multi-user.target"];
      after = ["network-online.target"];
      wants = ["network-online.target"];

      serviceConfig = {
        ExecStart = "${lib.getExe cfg.package} -config ${configFile}";
        Restart = "on-failure";
        RestartSec = "5s";

        DynamicUser = true;
        StateDirectory = "mendarr";
        StateDirectoryMode = "0750";
        PrivateTmp = true;
        ProtectHome = true;
        ProtectSystem = "strict";
        NoNewPrivileges = true;
        CapabilityBoundingSet = "";
        RestrictAddressFamilies = ["AF_INET" "AF_INET6" "AF_UNIX"];
        RestrictNamespaces = true;
        LockPersonality = true;
        MemoryDenyWriteExecute = true;
        SystemCallFilter = ["@system-service" "~@privileged"];
      } // lib.optionalAttrs (cfg.environmentFile != null) {
        EnvironmentFile = cfg.environmentFile;
      } // lib.optionalAttrs (cfg.loki.tlsCert != "") {
        Environment = [
          "MENDARR_LOKI_TLS_CERT=${cfg.loki.tlsCert}"
          "MENDARR_LOKI_TLS_KEY=${cfg.loki.tlsKey}"
        ];
      };
    };
  };
}
