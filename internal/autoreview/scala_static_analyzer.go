package autoreview

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

const scalaStaticAnalyzerName = "scala-static"

const trustedScalastyleConfigXML = `<scalastyle commentFilter="enabled">
  <name>TreeDB ReadOnly Scalastyle Config</name>
  <check level="error" class="org.scalastyle.file.FileTabChecker" enabled="false"/>
  <check level="warning" class="org.scalastyle.scalariform.ReturnChecker" enabled="true"/>
  <check level="warning" class="org.scalastyle.scalariform.NullChecker" enabled="true"/>
  <check level="warning" class="org.scalastyle.scalariform.EqualsHashCodeChecker" enabled="true"/>
  <check level="warning" class="org.scalastyle.scalariform.CyclomaticComplexityChecker" enabled="true">
    <parameters><parameter name="maximum"><![CDATA[15]]></parameter></parameters>
  </check>
  <check level="error" class="org.scalastyle.scalariform.EmptyClassChecker" enabled="true"/>
  <check level="warning" class="org.scalastyle.scalariform.CovariantEqualsChecker" enabled="true"/>
  <check level="warning" class="org.scalastyle.scalariform.IllegalImportsChecker" enabled="true">
    <parameters><parameter name="illegalImports"><![CDATA[sun._,java.awt._]]></parameter></parameters>
  </check>
</scalastyle>
`

var scalaToolAllowedEnvKeys = []string{
	"JAVA_HOME",
	"XDG_CACHE_HOME",
	"XDG_CONFIG_HOME",
	"LANG",
	"LC_ALL",
}

// ScalaStaticAnalyzer implements a strictly read-only StaticAnalyzer for Scala
// repositories using `scalastyle --config <trusted> --xmlOutput <tmp>`.
//
// Hard guard: ScalaStaticAnalyzer NEVER runs `sbt`, `scalac`, or `scalafix`,
// never loads repo `scalastyle-config.xml`, and forbids `--externalJar`.
type ScalaStaticAnalyzer struct {
	Timeout       time.Duration
	ScalastyleBin string
	Env           []string
	Logf          func(string, ...any)
}

func (a *ScalaStaticAnalyzer) Name() string {
	return scalaStaticAnalyzerName
}

func (a *ScalaStaticAnalyzer) Languages() []string {
	return []string{"scala"}
}

func (a *ScalaStaticAnalyzer) AnalyzeDiff(ctx context.Context, req StaticAnalyzeRequest) (StaticAnalyzeResult, error) {
	var timeout time.Duration
	var binOverride string
	var env []string
	if a != nil {
		timeout = a.Timeout
		binOverride = a.ScalastyleBin
		env = a.Env
	}
	return runWave4StaticAnalyzer(ctx, req, wave4AnalyzerSpec{
		Name:           scalaStaticAnalyzerName,
		DefaultLang:    "scala",
		DefaultBin:     "scalastyle",
		BinOverride:    binOverride,
		Timeout:        timeout,
		Extensions:     []string{".scala", ".sc"},
		AllowedEnvKeys: scalaToolAllowedEnvKeys,
		BaseEnv:        env,
		BuildRunner: func(procEnv []string) (wave4RunFunc, func(), error) {
			cfgPath, cleanupCfg, err := writeTempFileWithContent("treedb-scalastyle-*.xml", trustedScalastyleConfigXML)
			if err != nil {
				return nil, nil, err
			}
			run := func(rctx context.Context, binPath, worktreeDir string, relFiles []string, allowed map[string]struct{}) ([]StaticDiagnostic, error) {
				return runScalastyleXML(rctx, binPath, cfgPath, procEnv, worktreeDir, relFiles, allowed)
			}
			return run, cleanupCfg, nil
		},
	})
}

func validateScalastyleArgs(args []string, trustedCfgPath string) error {
	if err := validateNoDisallowedFlags("scalastyle", args, "--externaljar", "-e", "--output", "--xmlfile", "-w"); err != nil {
		return err
	}
	return validateTrustedConfigFlag("scalastyle", args, trustedCfgPath, "--config", "-c")
}

func runScalastyleXML(
	ctx context.Context,
	scalastyleBin, cfgPath string,
	env []string,
	worktreeRoot string,
	relFiles []string,
	allowed map[string]struct{},
) ([]StaticDiagnostic, error) {
	reportFile, err := os.CreateTemp("", "treedb-scalastyle-report-*.xml")
	if err != nil {
		return nil, err
	}
	reportPath := reportFile.Name()
	_ = reportFile.Close()
	defer os.Remove(reportPath)

	// For scalastyle 1.0.0 CLI: positional paths cannot be preceded by `--`,
	// so explicitly reject any path starting with `-` to prevent flag injection.
	for _, f := range relFiles {
		if strings.HasPrefix(f, "-") {
			return nil, fmt.Errorf("scalastyle refuses filename starting with '-': %q", f)
		}
	}
	args := make([]string, 0, len(relFiles)+6)
	args = append(args,
		"--config", cfgPath,
		"--xmlOutput", reportPath,
		"--quiet", "true",
	)
	args = append(args, relFiles...)
	if err := validateScalastyleArgs(args, cfgPath); err != nil {
		return nil, err
	}

	_, stderrStr, stdoutTrunc, stderrTrunc, runErr := execReadOnlyTool(
		ctx, scalastyleBin, args, env, worktreeRoot, defaultWave4MaxOutBytes, maxGoStaticStderrBytes,
	)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if stdoutTrunc || stderrTrunc {
		return nil, fmt.Errorf("scalastyle output exceeded limit")
	}
	// scalastyle exits 0 (clean/warnings) or 1 (errors found); exit 2+ is CLI/config error.
	if runErr != nil {
		var exitErr *exec.ExitError
		if !errors.As(runErr, &exitErr) || exitErr.ExitCode() != 1 {
			if stderrStr != "" {
				return nil, fmt.Errorf("%w: %s", runErr, stderrStr)
			}
			return nil, runErr
		}
	}
	data, rErr := readFileCapped(reportPath, defaultWave4MaxOutBytes)
	if rErr != nil {
		return nil, fmt.Errorf("read scalastyle xml report: %w", rErr)
	}
	if len(data) == 0 {
		if runErr != nil {
			return nil, fmt.Errorf("scalastyle exited with findings status but wrote empty xml report: %w", runErr)
		}
		return nil, nil
	}
	return parseCheckstyleXML(scalaStaticAnalyzerName, "scalastyle", data, worktreeRoot, allowed)
}
