{ pkgs, lib, ... }:
{
  imports = [ ./.devenv/sandbox.nix ];

  # The project paddock runs an agent in where the launch dir has no devenv.nix of its own.
  # A later layer's config/devenv.nix replaces this one. Each change shows as a diff and asks once.
  #
  # Every package comes from this one nixpkgs commit, read-only in the nix store; bump it to upgrade.
  # nixpkgs: github:NixOS/nixpkgs/619c39f6eac5d1ed6b8f073a9414baf7034b2356
  packages = with pkgs; [
    coreutils findutils gnugrep gnused gawk diffutils less which
    git gh ripgrep fd jq yq-go curl gnumake
    go nodejs python3
  ];

  sandbox = {
    enable = true;

    network = {
      # What the agents reach beyond their gateway and logins, which paddock adds itself.
      allow = [
        "github.com" "api.github.com" "codeload.github.com" "objects.githubusercontent.com"
        "raw.githubusercontent.com"
        "proxy.golang.org" "sum.golang.org" "registry.npmjs.org" "pypi.org" "files.pythonhosted.org"
      ]
      # L7: a method and a path let through only the matching requests (* is one path segment,
      # ** any number); nono reads the TLS to check them. Linux opens hosts whole only and refuses
      # a host listed this way, so these are macOS's.
      ++ lib.optionals pkgs.stdenv.isDarwin [
        "GET pkg.go.dev/**"           # Go package docs, read-only
        "GET formulae.brew.sh/api/**" # Homebrew's formula index, read-only
      ];
      # Logins the sandbox may open in the host browser, on macOS.
      browser = lib.optionals pkgs.stdenv.isDarwin
        [ "https://github.com" "https://claude.ai" "https://auth.openai.com" "http://localhost" ];
    };

    filesystem = {
      # The whole workspace, read-write: any repo under it is a working dir.
      write = [
        "~/workspace"
        # Shell history and jump database, shared with your shells outside.
        "~/.local/share/atuin" "~/.local/share/zoxide" "~/.cache/starship"
      ];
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
      # git push over ssh with the keys in your SSH agent (1Password); they never enter.
      sshAgent = true;
    };

    # Claude sessions message each other across sandboxes and projects, yours outside included.
    claude.messaging = true;
  };
}
