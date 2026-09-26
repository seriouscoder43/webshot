{pkgs, ...}: {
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
      settings.global.excludes = ["build/**" ".devenv/**" "**/*.gen.go"];
    };
  };
  git-hooks.hooks = {
    treefmt.enable = true;
    shellcheck = {
      enable = true;
      args = ["-x"];
    };
    unicode_hygiene = {
      enable = true;
      entry = "bash check_unicode_hygiene.sh";
      package = pkgs.bash;
      extraPackages = [pkgs.git pkgs.findutils pkgs.libiconv pkgs.ripgrep];
      language = "system";
      files = "";
      pass_filenames = false;
      always_run = true;
    };
  };
}
