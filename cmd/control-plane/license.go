package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/buildytech/control-plane/internal/edition"
	"github.com/buildytech/control-plane/internal/license"
)

// released is the release date of this binary (YYYY-MM-DD, set by the release workflow); empty for dev builds.
var released = ""

func releasedAt() time.Time {
	t, _ := time.Parse("2006-01-02", released)
	return t
}

// licenseCmd: license keygen|issue|verify (ADR 0004 section 2).
func licenseCmd(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: control-plane license keygen|issue|verify")
	}
	sub, args := args[0], args[1:]
	switch sub {
	case "keygen":
		fs := flag.NewFlagSet("license keygen", flag.ContinueOnError)
		id := fs.String("id", "", "key id (TEST-... for test keys)")
		out := fs.String("out", "", "private key file to create (0600, never commit it)")
		if err := fs.Parse(args); err != nil {
			return err
		}
		if *id == "" || *out == "" {
			return errors.New("--id and --out are required")
		}
		pub, priv, err := license.Keygen()
		if err != nil {
			return err
		}
		k := license.KeyFile{KeyID: *id, PublicKey: base64.StdEncoding.EncodeToString(pub), PrivateKey: base64.StdEncoding.EncodeToString(priv.Seed())}
		raw, _ := json.MarshalIndent(k, "", "  ")
		f, err := os.OpenFile(*out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		if _, err := f.Write(append(raw, '\n')); err != nil {
			f.Close()
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
		// The public key is not secret: print it for the trusted key list.
		fmt.Printf("key %s written to %s (0600)\npublic key: %s\n", *id, *out, k.PublicKey)
	case "issue":
		fs := flag.NewFlagSet("license issue", flag.ContinueOnError)
		tier := fs.String("tier", "", "regular or extended")
		host := fs.String("host", "", "the edition's appDomain, or * for a private install without a domain")
		days := fs.Int("days", 365, "updates period in days")
		key := fs.String("key", "", "private key file")
		licensee := fs.String("licensee", "", "purchase id (no names, no emails)")
		out := fs.String("out", "", "license.json to write (default: stdout)")
		if err := fs.Parse(args); err != nil {
			return err
		}
		if *tier == "" || *host == "" || *key == "" || *licensee == "" {
			return errors.New("--tier, --host, --key and --licensee are required")
		}
		kid, priv, err := license.LoadPrivate(*key)
		if err != nil {
			return err
		}
		p, err := license.Defaults(*tier, *host, time.Now(), *days, *licensee)
		if err != nil {
			return err
		}
		raw, err := license.Issue(priv, kid, p)
		if err != nil {
			return err
		}
		if *out == "" {
			_, err = os.Stdout.Write(raw)
			return err
		}
		return os.WriteFile(*out, raw, 0o644)
	case "verify":
		fs := flag.NewFlagSet("license verify", flag.ContinueOnError)
		host := fs.String("host", "", "check the host too (the edition's appDomain)")
		edf := fs.String("edition", "", "check against an edition.json (host and the compatibility table)")
		if err := fs.Parse(args); err != nil {
			return err
		}
		if fs.NArg() != 1 {
			return errors.New("usage: control-plane license verify [--host H] [--edition F] license.json")
		}
		raw, err := os.ReadFile(fs.Arg(0))
		if err != nil {
			return err
		}
		p, kid, err := license.Verify(raw, license.Trusted())
		if err != nil {
			return err
		}
		h := *host
		if *edf != "" {
			ed, err := edition.Load(*edf)
			if err != nil {
				return err
			}
			if h == "" && ed.Branding != nil {
				h = ed.Branding.AppDomain
			}
			if ps := edition.Check(ed, &edition.LicenseFacts{Tier: p.Tier, Host: p.Host}); len(ps) > 0 {
				return ps.Err()
			}
		}
		eff := license.ResolveBytes(raw, h, releasedAt(), license.Trusted())
		test := ""
		if eff.Test || len(kid) >= 4 && kid[:4] == "TEST" {
			test = " (TEST key: not for sale)"
		}
		fmt.Printf("valid: tier %s, host %s, licensee %s, users %s, cursorSdk %s, features %v, updates until %s, key %s%s\n",
			p.Tier, p.Host, p.Licensee, users(p.MaxUsers), p.CursorSdk, p.Features, p.UpdatesUntil.Format("2006-01-02"), kid, test)
		if eff.Base {
			return fmt.Errorf("base mode on this binary: %s", eff.Reason)
		}
	default:
		return fmt.Errorf("unknown license command %q (keygen, issue, verify)", sub)
	}
	return nil
}

func users(n int) string {
	if n == 0 {
		return "unlimited"
	}
	return fmt.Sprint(n)
}

// editionCmd: edition check|migrate.
func editionCmd(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: control-plane edition check [--license F] edition.json | edition migrate [--write] edition.json")
	}
	sub, args := args[0], args[1:]
	switch sub {
	case "check":
		fs := flag.NewFlagSet("edition check", flag.ContinueOnError)
		lf := fs.String("license", "", "license.json to check against")
		asJSON := fs.Bool("json", false, "print the problems as JSON")
		if err := fs.Parse(args); err != nil {
			return err
		}
		if fs.NArg() != 1 {
			return errors.New("usage: control-plane edition check [--license F] [--json] edition.json")
		}
		raw, err := os.ReadFile(fs.Arg(0))
		if err != nil {
			return err
		}
		ed, perr := edition.Parse(raw)
		var ps edition.Problems
		if perr != nil {
			if ed == nil {
				var e edition.Edition
				if json.Unmarshal(raw, &e) != nil || e.Profile == "" {
					return perr
				}
				ed = &e
			}
		}
		var facts *edition.LicenseFacts
		if *lf != "" {
			lraw, err := os.ReadFile(*lf)
			if err != nil {
				return err
			}
			p, _, err := license.Verify(lraw, license.Trusted())
			if err != nil {
				return err
			}
			facts = &edition.LicenseFacts{Tier: p.Tier, Host: p.Host}
		}
		ps = edition.Check(ed, facts)
		if perr != nil && len(ps) == 0 {
			return perr
		}
		if *asJSON {
			b, _ := json.MarshalIndent(ps, "", "  ")
			fmt.Println(string(b))
		} else {
			for _, p := range ps {
				fmt.Printf("FAIL %s: %s\n     hint: %s\n", p.Rule, p.Error, p.Hint)
			}
		}
		if len(ps) > 0 {
			return fmt.Errorf("%d problem(s)", len(ps))
		}
		fmt.Printf("ok: %s (%s, tier %s, security %s)\n", ed.Edition, ed.Profile, orDash(edition.TierOf(ed, facts)), ed.SecurityLevel())
	case "migrate":
		fs := flag.NewFlagSet("edition migrate", flag.ContinueOnError)
		write := fs.Bool("write", false, "rewrite the file in place (default: print)")
		if err := fs.Parse(args); err != nil {
			return err
		}
		if fs.NArg() != 1 {
			return errors.New("usage: control-plane edition migrate [--write] edition.json")
		}
		raw, err := os.ReadFile(fs.Arg(0))
		if err != nil {
			return err
		}
		out, from, changed, err := edition.Migrate(raw)
		if err != nil {
			return err
		}
		if !changed {
			fmt.Fprintf(os.Stderr, "%s is current (schemaVersion %d)\n", fs.Arg(0), from)
			return nil
		}
		if *write {
			fmt.Fprintf(os.Stderr, "%s: schemaVersion %d -> %d\n", fs.Arg(0), from, edition.CurrentSchemaVersion)
			return os.WriteFile(fs.Arg(0), out, 0o644)
		}
		_, err = os.Stdout.Write(out)
		return err
	default:
		return fmt.Errorf("unknown edition command %q (check, migrate)", sub)
	}
	return nil
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
