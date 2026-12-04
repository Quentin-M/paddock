# Paddock's default sandbox. paddock uses the first devenv.nix it finds, whole; it replaces this file:
#   1. devenv.nix in the launch dir or a parent         the project's own
#   2. $HARNESS_LAYERS dirs, last first: config/devenv.nix
#   3. $XDG_CONFIG_HOME/paddock/config/devenv.nix       this machine's layer (~/.config/paddock), in no repo
#   4. <superproject>/.agents/config/devenv.nix         the repo holding paddock as a submodule
#   5. <paddock>/config/devenv.nix                      this file, read from the checkout at launch
#
# To add to it instead, without a project's own: the first config/devenv.local.nix in layers 2-4 is
# merged on top. Lists append, so it holds only the extras, e.g.
#   { pkgs, ... }: { packages = [ pkgs.uv ]; sandbox.network.allow = [ "mcp.corp.example" ]; }
# A single value set in both files conflicts; lib.mkForce in devenv.local.nix wins.
#
# Every package comes from those flake sources, read-only in the nix store; bump it to upgrade.
# input nixpkgs: github:NixOS/nixpkgs/619c39f6eac5d1ed6b8f073a9414baf7034b2356
# input qpkgs: github:Quentin-M/nix
{ pkgs, lib, options, inputs, ... }:
let
  qpkgs = inputs.qpkgs.overlays.default pkgs pkgs;
in
{
  imports = [ ./.devenv/sandbox.nix ];

  packages = with pkgs; [
    coreutils findutils gnugrep gnused gawk diffutils less which
    git gh ripgrep fd jq yq-go curl gnumake
    go nodejs python3 awscli2 kubectl kubelogin-oidc
    qpkgs.swarm # agent rooms over the Mac's Redis, for the swarm skills
  ] ++ lib.optionals stdenv.isDarwin [ _1password-cli ]; # op for isolation."1password"

  sandbox = {
    enable = true;

    network = {
      # What the agents reach beyond their gateway, logins and GitHub, which paddock and
      # isolation.github add.
      allow = [
        "proxy.golang.org" "sum.golang.org" "registry.npmjs.org" "pypi.org" "files.pythonhosted.org"
        # Slack's MCP server; its OAuth authorizes and swaps tokens on slack.com.
        "mcp.slack.com" "slack.com"
      ]
      # L7: a method and a path let through only the matching requests (* is one path segment,
      # ** any number); nono reads the TLS to check them. Linux opens hosts whole only and refuses
      # a host listed this way, so these are macOS's.
      ++ lib.optionals pkgs.stdenv.isDarwin [
        "GET pkg.go.dev/**"           # Go package docs, read-only
        "GET formulae.brew.sh/api/**" # Homebrew's formula index, read-only
      ];
      # swarm's Redis on the Mac.
      ports.host = [ 6379 ];
      # Logins the sandbox may open in the host browser, on macOS.
      browser = lib.optionals pkgs.stdenv.isDarwin
        [ "https://github.com" "https://claude.ai" "https://auth.openai.com" "https://slack.com" "http://localhost" ];
    };

    filesystem = {
      # The whole workspace, read-write: any repo under it is a working dir.
      write = [
        "~/workspace"
        # Shell history and jump database, shared with your shells outside.
        "~/.local/share/atuin" "~/.local/share/zoxide" "~/.cache/starship"
      ] ++ lib.optionals pkgs.stdenv.isDarwin [ "~/Library/Application Support/zoxide" ];
      read = [
        "~/.gitconfig" "~/.config/git"
        # Your own zsh inside, read-only: its config, prompt and caches.
        "~/.zshenv" "~/.zshrc" "~/.config/zsh" "~/.config/starship.toml" "~/.config/fsh"
        "~/.config/atuin" "~/.cache"
      ];
      list = [ "/" "/Users" "~" "~/.config" ];
    };

    isolation = {
      # Agent logins and the gateway's key helper cache live in the login Keychain.
      keychain = true;
      # Paste screenshots into the agent.
      clipboard = true;
      # op inside (make nix-push, op run): the 1Password app asks before it hands anything over.
      "1password" = true;
      # git push over ssh with the keys in your SSH agent (1Password), and commit signing.
      ssh = true;
      # aws and kubectl with your profiles and clusters.
      aws = true;
      kube = true;
      # gh and git over https: the org's PRs, issues and Actions from any session.
      github = true;
    };

    # A swarm worker's identity, set by the worker loop outside.
    env.pass = options.sandbox.env.pass.default ++ [ "SWARM_AGENT" "SWARM_SESSION" "SWARM_ROOM" "SWARM_REDIS_URL" ];

    # Claude sessions message each other across sandboxes and projects, yours outside included.
    claude.messaging = true;
  };
}
