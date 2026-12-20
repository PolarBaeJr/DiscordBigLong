package bot

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
)

const usageText = `discord-bot run
discord-bot version
discord-bot config check
discord-bot db migrate
discord-bot db replay-journal
discord-bot commands deploy --scope global|guild [--guild-id ID] [--dry-run]
discord-bot commands list --scope global|guild [--guild-id ID]
discord-bot commands delete --scope global|guild [--guild-id ID] --id ID [--apply]`

func Run(ctx context.Context, args []string, out io.Writer, version string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" {
		fmt.Fprintln(out, usageText)
		return nil
	}
	if args[0] == "version" && len(args) == 1 {
		fmt.Fprintln(out, version)
		return nil
	}
	env, err := ReadEnvironment()
	if err != nil {
		return err
	}
	switch args[0] {
	case "run":
		if len(args) != 1 {
			return errors.New("usage: discord-bot run")
		}
		c, err := loadConfig(env)
		if err != nil {
			return err
		}
		return service(ctx, c)
	case "config":
		if len(args) != 2 || args[1] != "check" {
			return errors.New("usage: discord-bot config check")
		}
		c, err := loadConfig(env)
		if err != nil {
			return err
		}
		if _, err := loadPrompts(); err != nil {
			return err
		}
		if c.DB.Driver == "duckdb" && !duckDBEnabled {
			_, err := openDuck(c.DB.Path)
			return err
		}
		models := []Fields{}
		for _, r := range c.Routes {
			models = append(models, Fields{"id": r.RouteID, "model": r.Model, "api": first(r.API, "openai")})
		}
		var embed *string
		if c.Embed != nil {
			embed = &c.Embed.Model
		}
		_, err = fmt.Fprintln(out, compactJSON(Fields{"profile": c.Profile, "database": c.DB.Driver, "concurrency": c.Concurrency,
			"chatRoutes": models, "embedding": embed, "search": c.SearchURL != "", "ocr": c.OCR, "summary": c.Summary}))
		return err
	case "db":
		if len(args) != 2 || (args[1] != "migrate" && args[1] != "replay-journal") {
			return errors.New("usage: discord-bot db migrate|replay-journal")
		}
		return dbCommand(ctx, env, args[1], out)
	case "commands":
		return commandsCLI(ctx, env, args[1:], out)
	default:
		return errors.New("unknown operation; run discord-bot --help")
	}
}
func readProfile(env Environment) (string, error) {
	id := env("BOT_PROFILE")
	if id == "" {
		value, e := os.ReadFile("bot-profile")
		if e != nil && !errors.Is(e, os.ErrNotExist) {
			return "", errors.New("cannot read bot-profile")
		}
		id = first(strings.TrimSpace(string(value)), profileID)
	}
	if id != profileID {
		return "", fmt.Errorf("Set BOT_PROFILE or bot-profile to %s", profileID)
	}
	return id, nil
}
func dbCommand(ctx context.Context, env Environment, op string, out io.Writer) error {
	c, err := readDatabase(env)
	if err != nil {
		return err
	}
	s, err := openStore(c)
	if err != nil {
		return err
	}
	defer s.db.Close()
	j, err := openJournal(spoolDirectory(env), s.apply)
	if err != nil {
		return err
	}
	defer j.close()
	if op == "migrate" {
		if err := s.migrate(ctx); err != nil {
			return err
		}
		fmt.Fprintln(out, "Database schema is up to date.")
		return nil
	}
	if err := s.verify(ctx); err != nil {
		return err
	}
	if err := j.flush(ctx); err != nil {
		return err
	}
	fmt.Fprintln(out, "Journal replay complete.")
	return nil
}

type cliScope struct {
	global  bool
	guildID string
}

func commandsCLI(ctx context.Context, env Environment, args []string, out io.Writer) error {
	if len(args) == 0 || (args[0] != "deploy" && args[0] != "list" && args[0] != "delete") {
		return errors.New("usage: discord-bot commands deploy|list|delete --scope global|guild")
	}
	op := args[0]
	p := flag.NewFlagSet("commands "+op, flag.ContinueOnError)
	p.SetOutput(io.Discard)
	scope := p.String("scope", "", "global or guild")
	guild := p.String("guild-id", "", "Discord guild ID")
	preview, apply, id := false, false, ""
	if op == "deploy" {
		p.BoolVar(&preview, "dry-run", false, "print payload without connecting")
	}
	if op == "delete" {
		p.BoolVar(&apply, "apply", false, "delete the named ID")
		p.StringVar(&id, "id", "", "Discord command ID")
	}
	if err := p.Parse(args[1:]); err != nil {
		return err
	}
	if p.NArg() != 0 {
		return errors.New("unexpected positional command argument")
	}
	target := cliScope{global: *scope == "global", guildID: *guild}
	switch *scope {
	case "global":
		if target.guildID != "" {
			return errors.New("--guild-id is valid only for guild scope")
		}
	case "guild":
		target.guildID = first(target.guildID, env("DISCORD_TEST_GUILD_ID"))
		if target.guildID == "" && !preview {
			return errors.New("set DISCORD_TEST_GUILD_ID or --guild-id")
		}
		if target.guildID != "" && !snowflakePattern.MatchString(target.guildID) {
			return errors.New("invalid guild ID")
		}
	default:
		return errors.New("set --scope global or --scope guild")
	}
	if op == "delete" && !snowflakePattern.MatchString(id) {
		return errors.New("set a valid --id from commands list")
	}
	if _, err := readProfile(env); err != nil {
		return err
	}
	f, err := readFileConfig(env)
	if err != nil {
		return err
	}
	cmds := catalog(target.global, f.Catchup)
	if preview {
		_, err := fmt.Fprintln(out, compactJSON(Fields{"scope": *scope, "commands": cmds}))
		return err
	}
	c, err := credentials(env)
	if err != nil {
		return err
	}
	client, err := makeDiscord(c)
	if err != nil {
		return err
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		client.Close(ctx)
	}()
	return operateCommands(ctx, client.Rest, c, target, op, id, apply, cmds, out)
}

type commandREST interface {
	rest.Applications
}

func operateCommands(ctx context.Context, api commandREST, c Credentials, target cliScope, op, id string, apply bool, cmds []discord.ApplicationCommandCreate, out io.Writer) error {
	opt := rest.WithCtx(ctx)
	app, err := api.GetCurrentApplication(opt)
	if err != nil {
		return errors.New("could not verify Discord application for token")
	}
	if c.ApplicationID != "" && c.ApplicationID != app.ID.String() {
		return errors.New("DISCORD_APPLICATION_ID does not match this bot token")
	}
	guild := sid(target.guildID)
	scope := "global"
	if !target.global {
		scope = "guild " + target.guildID
	}
	if op == "deploy" {
		for _, command := range cmds {
			if target.global {
				_, err = api.CreateGlobalCommand(app.ID, command, opt)
			} else {
				_, err = api.CreateGuildCommand(app.ID, guild, command, opt)
			}
			if err != nil {
				return fmt.Errorf("could not register /%s in application %s (%s): %w", command.CommandName(), app.ID, scope, err)
			}
			fmt.Fprintf(out, "Registered /%s in application %s (%s)\n", command.CommandName(), app.ID, scope)
		}
		return nil
	}
	var existing []discord.ApplicationCommand
	if target.global {
		existing, err = api.GetGlobalCommands(app.ID, false, opt)
	} else {
		existing, err = api.GetGuildCommands(app.ID, guild, false, opt)
	}
	if err != nil {
		return fmt.Errorf("could not list commands in application %s (%s): %w", app.ID, scope, err)
	}
	if op == "list" {
		fmt.Fprintf(out, "Application %s (%s)\n", app.ID, scope)
		for _, cmd := range existing {
			fmt.Fprintf(out, "%s\t%s\t%d\n", cmd.ID(), cmd.Name(), cmd.Type())
		}
		return nil
	}
	for _, cmd := range existing {
		if cmd.ID().String() != id {
			continue
		}
		if cmd.Type() != discord.ApplicationCommandTypeSlash {
			return errors.New("the selected ID is not a slash command")
		}
		fmt.Fprintf(out, "/%s (%s) in application %s (%s)\n", cmd.Name(), cmd.ID(), app.ID, scope)
		if !apply {
			fmt.Fprintln(out, "Preview only. Add --apply to delete this exact command.")
			return nil
		}
		if target.global {
			err = api.DeleteGlobalCommand(app.ID, cmd.ID(), opt)
		} else {
			err = api.DeleteGuildCommand(app.ID, guild, cmd.ID(), opt)
		}
		if err != nil {
			return fmt.Errorf("could not delete selected command: %w", err)
		}
		fmt.Fprintln(out, "Command deleted.")
		return nil
	}
	return errors.New("command ID not found in the selected application and scope")
}
