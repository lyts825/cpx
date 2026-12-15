package cli

import (
	"context"
	"fmt"
	"io"

	"cpx/internal/teamcache"
)

func teamCommand(ctx context.Context, parent command, args []string, inv Invocation, out io.Writer) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		commandHelp(out, parent, inv.Color, len(args) == 1 && args[0] == "--help")
		return nil
	}
	sub, ok := lookupSubcommand(parent, args[0])
	if !ok {
		return withHint(usageError("team 未知子命令 %q", args[0]), suggestSubcommand("team", args[0], subcommandNames(parent)))
	}
	o, err := parse(sub, args[1:])
	if err != nil {
		return err
	}
	if o.help {
		commandHelp(out, sub, inv.Color, o.helpLong)
		return nil
	}
	if len(o.positional) != 0 || ((sub.name == "init" || sub.name == "trust") && o.values["directory"] == "") ||
		(sub.name == "trust" && o.values["public-key"] == "") {
		return usageError("用法 cpx %s", sub.usage)
	}
	p, err := teamcache.Configure(ctx, sub.name, o.values["directory"], o.values["public-key"])
	if err != nil {
		return err
	}
	if o.values["json"] != "" {
		return writeJSON(out, p)
	}
	if !p.Enabled {
		_, err = fmt.Fprintln(out, "Team 共享缓存未启用")
		return err
	}
	role := "只读"
	if p.Role == "publisher" {
		role = "发布者（需显式使用 --publish-cache）"
	}
	_, err = fmt.Fprintf(out, "Team 共享目录  %s\n权限  %s\n公钥  %s\n构建者 SHA-256  %s\n", p.Directory, role, p.PublicKey, p.Builder)
	return err
}
