# The devenv module behind the sandbox.* options. paddock carries this file and writes it to a
# project's .devenv/sandbox.nix before every evaluation; edits there are overwritten.
# A project's sandbox policy as typed options. Evaluation only produces data (policy.json).
{ config, lib, pkgs, ... }:
let
  inherit (lib) mkOption types;
  cfg = config.sandbox;

  # No quotes or backslashes: these strings end up inside JSON and Seatbelt literals. A ..
  # component never matches a resolved path, so a rule holding one would silently match nothing.
  path = types.addCheck (types.strMatching ''^(~|~/[^"\\]*|/[^"\\]*|\./[^"\\]*)$'')
    (p: builtins.match "(.*/)?\\.\\.(/.*)?" p == null);
  # "host", "host/path" or "METHOD host/path"; "*.host" for every name under host.
  rule = types.strMatching ''^((\*|GET|HEAD|POST|PUT|PATCH|DELETE) )?(\*\.)?[a-z0-9]([a-z0-9.-]*[a-z0-9])?(/[^"\\ ]*)?$'';
  # An https origin, or http://localhost for local pages.
  origin = types.strMatching ''^(https://[a-z0-9]([a-z0-9.-]*[a-z0-9])?(:[0-9]+)?|http://localhost)$'';
  envName = types.strMatching "^[A-Za-z_][A-Za-z0-9_]*$";
  opRef = types.strMatching ''^op://[A-Za-z0-9 ._/-]+$'';

  policy = (pkgs.formats.json { }).generate "sbx-policy.json" (removeAttrs cfg [ "enable" "policy" ]);
in
{
  options.sandbox = {
    enable = lib.mkEnableOption "a fresh sandbox around every shell of this project";

    filesystem = {
      read = mkOption {
        type = types.listOf path;
        default = [ ];
        example = [ "~/.kube/config" ];
        description = "Readable paths beyond the OS, the nix store, the project and the session. ~ is $HOME, ./ the project.";
      };
      write = mkOption {
        type = types.listOf path;
        default = [ ];
        example = [ "~/.kube/cache" ];
        description = "Readable and writable paths beyond the project and the session directory. A directory directly under ~/.local/share, ~/.cache or ~/.local/state also appears under the session's own XDG directory.";
      };
      list = mkOption {
        type = types.listOf path;
        default = [ ];
        example = [ "~" "~/.config" ];
        description = "Directories whose entry names are visible, not their contents. zsh with NO_CASE_GLOB reads every directory on the way to a file it globs. Linux shows only the names of what is granted under them.";
      };
      deny = mkOption {
        type = types.listOf path;
        default = [ ];
        example = [ "./.env" ];
        description = "Paths with no access at all, whatever else allows them.";
      };
    };

    network = {
      allow = mkOption {
        type = types.listOf rule;
        default = [ ];
        example = [ "registry.npmjs.org" "GET api.github.com/repos/my-org/**" ];
        description = "What the sandbox may reach; everything else is refused. A host alone opens it whole; *.host opens every name under it. With a path, and optionally a method in front, only matching requests pass: * matches one path segment, ** any number. Such a host has its TLS inspected by the session proxy. Linux opens hosts whole only and refuses a host listed with a path.";
      };
      ports = {
        host = mkOption {
          type = types.listOf types.port;
          default = [ ];
          example = [ 9222 ];
          description = "Loopback ports served on the laptop that the sandbox may connect to, e.g. 9222 for Chrome DevTools.";
        };
        sandbox = mkOption {
          type = types.listOf types.port;
          default = [ ];
          example = [ 8000 ];
          description = "Loopback ports the sandbox may serve, reachable from the laptop, e.g. the callback of a browser login.";
        };
      };
      browser = mkOption {
        type = types.listOf origin;
        default = [ ];
        example = [ "https://device.sso.us-east-1.amazonaws.com" ];
        description = "Origins the sandbox may ask the host browser to open: open <url> and $BROWSER work for these only. http://localhost stands for local pages. macOS only.";
      };
    };

    env.pass = mkOption {
      type = types.listOf envName;
      default = [ "TERM" "COLORTERM" "TERM_PROGRAM" "LANG" "LC_ALL" "LC_CTYPE" "TZ" "USER" "LOGNAME" "NIX_SSL_CERT_FILE" "NODE_EXTRA_CA_CERTS" ];
      description = "Host variables copied into the sandbox. Everything else is dropped.";
    };

    secrets = mkOption {
      type = types.attrsOf opRef;
      default = { };
      example = { DATABASE_URL = "op://Dev/app-db/url"; };
      description = "Variables resolved from 1Password on the host when a session starts. Never stored.";
    };

    record = mkOption {
      type = types.bool;
      default = false;
      description = "Record the terminal of every session into the audit log: everything shown on screen, secrets included. Read one back with paddock transcript or replay. macOS only.";
    };


    claude.messaging = mkOption {
      type = types.bool;
      default = false;
      description = "Claude Code's cross-session messages: a session inside reaches every other session on the laptop, sandboxed or not, in any project, and they reach it. A session acts on what it is sent with its own access, so this opens a way out of the sandbox.";
    };

    # What stays shared with the laptop. Each is closed unless set here.
    isolation = {
      clipboard = mkOption {
        type = types.bool;
        default = false;
        description = "Reach the system clipboard, e.g. to paste an image into Claude Code. macOS only.";
      };

      keychain = mkOption {
        type = types.bool;
        default = false;
        description = "Reach the login Keychain: Claude Code's gateway key cache and MCP OAuth tokens live there. macOS only.";
      };

      "1password" = mkOption {
        type = types.bool;
        default = false;
        description = "Let op reach the 1Password app, which asks for approval before it hands any item over. op's config dir is writable; the vault files stay out. macOS only.";
      };

      github = mkOption {
        type = types.bool;
        default = false;
        description = "gh and git over https: GitHub's hosts, ~/.config/gh read-only, GH_TOKEN, GITHUB_TOKEN and GH_HOST passed in. On macOS gh keeps its token in the login Keychain, so this opens the Keychain too.";
      };

      ipc = mkOption {
        type = types.bool;
        default = false;
        description = "Shared memory and semaphores between processes (System V and POSIX), which Postgres needs.";
      };

      ssh = mkOption {
        type = types.bool;
        default = false;
        description = "Reach the SSH agent in $SSH_AUTH_SOCK, so git push and ssh work inside. ssh goes through the session proxy to a host network.allow names (github.com for git). ~/.ssh/config, known_hosts, and the signing key and allowed signers your git config names are readable; no other key is.";
      };

      aws = mkOption {
        type = types.bool;
        default = false;
        description = "The AWS CLI and SDKs with your profiles: ~/.aws read-only, its SSO and CLI token caches writable, AWS's hosts, AWS_PROFILE and AWS_REGION passed in. aws sso login opens the portal and the OIDC page of each sso_region in ~/.aws/config, and its callback lands on a loopback port. The browser is macOS only; elsewhere use --use-device-code.";
      };

      kube = mkOption {
        type = types.bool;
        default = false;
        description = "kubectl with your clusters: ~/.kube and $KUBECONFIG read-only, ~/.kube/cache writable, and the API server of every cluster they list. An EKS token comes from aws, so EKS needs isolation.aws too.";
      };

      nix.daemon = mkOption {
        type = types.bool;
        default = false;
        description = "Let the sandbox talk to the nix daemon. It can then build and fetch anything.";
      };
    };

    policy = mkOption {
      type = types.package;
      readOnly = true;
      internal = true;
      default = policy;
    };
  };

  config = lib.mkIf cfg.enable {
    env.SBX_POLICY = "${cfg.policy}";
  };
}
