package boot

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"

	"HyperBot/service/adapter/im"
	"HyperBot/service/api"
	"HyperBot/service/engine/config"
	"HyperBot/service/gateway"
	"HyperBot/service/httpapi"
	"HyperBot/service/layout"
	"golang.org/x/term"
)

const (
	initAnthropicDefaultModel   = "claude-sonnet-4-5"
	initAnthropicDefaultBaseURL = "https://api.anthropic.com"
	initAnthropicDefaultCtxWin  = "200000"
)

// Init 启动交互式 CLI 初始化向导，面向首次配置与无头服务器场景，写入 gateway/gateway.db、默认 main Agent、http/config.json 与可选 adapters/im/im.db。
func Init(opts EnvOptions) error {
	return RunInitWithOptions(os.Stdin, os.Stdout, opts)
}

// RunInit 使用指定的输入/输出流执行交互式初始化向导，便于 CLI 与单元测试复用。
func RunInit(in io.Reader, out io.Writer) error {
	return RunInitWithOptions(in, out, EnvOptions{})
}

// RunInitWithOptions 使用指定的输入/输出流与环境覆盖项执行交互式初始化向导。
func RunInitWithOptions(in io.Reader, out io.Writer, opts EnvOptions) error {
	if in == nil {
		in = os.Stdin
	}
	if out == nil {
		out = os.Stdout
	}

	homeDir, err := ResolveHomeDirWith(opts.HomeDir)
	if err != nil {
		return err
	}
	if err := ensureInitDirectories(homeDir); err != nil {
		return err
	}

	home := layout.NewHome(homeDir)
	gatewayDBPath := home.GatewayDB()
	httpConfigPath := home.HTTPConfig()
	imDBPath := home.IMDB()

	store := gateway.NewConfigStore(gateway.StoreOptions{
		DBPath:  gatewayDBPath,
		HomeDir: homeDir,
	})
	defer func() { _ = store.Close() }()
	cfg, err := store.LoadOrInit()
	if err != nil {
		return fmt.Errorf("existing gateway store (%s) or observability config is invalid (fix or remove it before running init): %w", gatewayDBPath, err)
	}

	httpStore := httpapi.NewConfigStore(httpConfigPath)
	if _, err := httpStore.Load(); err != nil {
		return fmt.Errorf("existing %s is invalid (fix or remove it before running init): %w", httpConfigPath, err)
	}

	imStore, err := im.OpenStore(im.StoreOptions{
		DBPath: imDBPath,
		HasAgent: func(agentID string) bool {
			snap := store.Snapshot()
			if snap == nil {
				return false
			}
			_, ok := snap.Agents[agentID]
			return ok
		},
	})
	if err != nil {
		return fmt.Errorf("existing %s is invalid (fix or remove it before running init): %w", imDBPath, err)
	}
	if _, err := imStore.SnapshotE(); err != nil {
		_ = imStore.Close()
		return fmt.Errorf("existing %s is invalid (fix or remove it before running init): %w", imDBPath, err)
	}
	defer func() { _ = imStore.Close() }()

	p := &initPrompter{
		in:  in,
		r:   bufio.NewReader(in),
		out: out,
	}

	fmt.Fprintf(out, "HyperBot setup (%s)\n\n", homeDir)

	alreadyConfigured := gateway.HasValidModels(cfg)
	configureModel := true
	if alreadyConfigured {
		fmt.Fprintf(out, "Existing configuration detected:\n")
		fmt.Fprintf(out, "  Models: %s\n", strings.Join(slices.Sorted(maps.Keys(cfg.Models)), ", "))
		if len(cfg.Agents) > 0 {
			fmt.Fprintf(out, "  Agents: %s\n", strings.Join(slices.Sorted(maps.Keys(cfg.Agents)), ", "))
		}
		fmt.Fprintln(out)
		configureModel, err = p.promptYesNo("Add or update a model preset?", false)
		if err != nil {
			return err
		}
	}

	if configureModel {
		cfg, err = runInitModelWizard(p, store, cfg, alreadyConfigured)
		if err != nil {
			return err
		}
	}

	if cfg != nil && len(cfg.Agents) > 0 {
		fmt.Fprintln(out)
		imTypes := imStore.IMTypes()
		imNames := make([]string, len(imTypes))
		for i, spec := range imTypes {
			imNames[i] = spec.Type
		}
		imPrompt := "Configure an IM channel now?"
		if len(imNames) > 0 {
			imPrompt = fmt.Sprintf("Configure an IM channel (%s) now?", strings.Join(imNames, " / "))
		}
		configureIM, err := p.promptYesNo(imPrompt, false)
		if err != nil {
			return err
		}
		if configureIM {
			targetAgent := selectInitIMAgent(cfg.Agents)
			if err := runInitIMWizard(p, imStore, targetAgent); err != nil {
				return err
			}
		}
	}

	httpCfg, err := httpStore.Ensure()
	if err != nil {
		return fmt.Errorf("initialize %s: %w", httpConfigPath, err)
	}

	fmt.Fprintln(out)
	fmt.Fprintln(out, "Setup complete:")
	fmt.Fprintf(out, "  Home:     %s\n", homeDir)
	if _, statErr := os.Stat(gatewayDBPath); statErr == nil {
		fmt.Fprintf(out, "  Gateway:  %s (mode 0600)\n", gatewayDBPath)
	}
	if cfg != nil && len(cfg.Agents) > 0 {
		ids := slices.Sorted(maps.Keys(cfg.Agents))
		fmt.Fprintf(out, "  Agents:   %s (%s)\n", strings.Join(ids, ", "), home.AgentsDir())
	}
	fmt.Fprintf(out, "  HTTP:     %s (addr=%s, token stored with mode 0600)\n", httpConfigPath, httpCfg.Addr)
	fmt.Fprintf(out, "  IM Store: %s (mode 0600)\n", imDBPath)
	fmt.Fprintln(out)
	fmt.Fprintln(out, "Next steps:")
	fmt.Fprintln(out, "  1. Start the daemon:  HyperBot serve")
	fmt.Fprintln(out, "  2. Open the TUI:      HyperBot")
	return nil
}

func ensureInitDirectories(homeDir string) error {
	home := layout.NewHome(homeDir)
	dirs := []struct {
		path string
		perm os.FileMode
	}{
		{home.Dir(), 0o755},
		{home.GatewayDir(), 0o700},
		{home.HTTPDir(), 0o700},
		{home.RunDir(), 0o700},
		{home.AdaptersDir(), 0o700},
		{home.CacheDir(), 0o755},
		{home.LogsDir(), 0o755},
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d.path, d.perm); err != nil {
			return fmt.Errorf("create directory %s: %w", d.path, err)
		}
	}
	return nil
}

func defaultInitPresetName(cfg *gateway.GatewayConfig, alreadyConfigured bool) string {
	if !alreadyConfigured && cfg != nil && len(cfg.Models) > 0 {
		if _, ok := cfg.Models[gateway.DefaultModelPreset]; ok {
			return gateway.DefaultModelPreset
		}
		return slices.Sorted(maps.Keys(cfg.Models))[0]
	}
	return gateway.DefaultModelPreset
}

func selectInitIMAgent(agents map[string]gateway.AgentConfig) string {
	if _, ok := agents[gateway.DefaultAgentID]; ok {
		return gateway.DefaultAgentID
	}
	ids := slices.Sorted(maps.Keys(agents))
	if len(ids) == 0 {
		return ""
	}
	return ids[0]
}

func runInitModelWizard(p *initPrompter, store *gateway.ConfigStore, cfg *gateway.GatewayConfig, alreadyConfigured bool) (*gateway.GatewayConfig, error) {
	fmt.Fprintln(p.out, "Model preset configuration:")
	defaultPreset := defaultInitPresetName(cfg, alreadyConfigured)

	var preset string
	for {
		val, err := p.promptDefault("Preset name", defaultPreset)
		if err != nil {
			return nil, err
		}
		if err := gateway.ValidateModelPresetName(val); err != nil {
			fmt.Fprintf(p.out, "  Invalid preset name: %v\n", err)
			continue
		}
		preset = val
		break
	}

	existingFields, hasExisting := store.ModelPresetFields(preset)
	defModel := gateway.DefaultGatewayConfig().Models[gateway.DefaultModelPreset]
	defAPIType := defModel.APIType
	if hasExisting && strings.TrimSpace(existingFields[api.ModelFieldAPIType]) != "" {
		defAPIType = existingFields[api.ModelFieldAPIType]
	}

	var apiType string
	for {
		val, err := p.promptDefault("API type (openai / anthropic)", defAPIType)
		if err != nil {
			return nil, err
		}
		val = strings.ToLower(strings.TrimSpace(val))
		if err := gateway.ValidateAPIType(val); err != nil {
			fmt.Fprintf(p.out, "  %v\n", err)
			continue
		}
		apiType = val
		break
	}

	defModelName := defModel.Model
	defBaseURL := defModel.BaseURL
	defCtxWin := strconv.Itoa(defModel.ContextWindow)
	defReasoning := defModel.ReasoningEffort
	defVision := defModel.Vision
	existingAPIKey := ""

	if hasExisting {
		defModelName = existingFields[api.ModelFieldModel]
		defBaseURL = existingFields[api.ModelFieldBaseURL]
		defCtxWin = existingFields[api.ModelFieldContextWindow]
		defReasoning = existingFields[api.ModelFieldReasoningEffort]
		defVision = strings.EqualFold(strings.TrimSpace(existingFields[api.ModelFieldVision]), "true")
		existingAPIKey = strings.TrimSpace(existingFields[api.ModelFieldAPIKey])
	} else if apiType == config.APITypeAnthropic {
		defModelName = initAnthropicDefaultModel
		defBaseURL = initAnthropicDefaultBaseURL
		defCtxWin = initAnthropicDefaultCtxWin
	}

	for {
		modelName, err := p.promptRequiredDefault("Model", defModelName)
		if err != nil {
			return nil, err
		}
		baseURL, err := p.promptRequiredDefault("Base URL", defBaseURL)
		if err != nil {
			return nil, err
		}

		apiKey, err := promptInitAPIKey(p, existingAPIKey)
		if err != nil {
			return nil, err
		}

		ctxWin, err := promptInitContextWindow(p, defCtxWin)
		if err != nil {
			return nil, err
		}

		reasoning, err := p.promptOptionalDefault("Reasoning effort (optional, e.g. low/medium/high)", defReasoning)
		if err != nil {
			return nil, err
		}

		vision, err := p.promptYesNo("Enable vision support?", defVision)
		if err != nil {
			return nil, err
		}

		fields := map[string]string{
			api.ModelFieldAPIType:         apiType,
			api.ModelFieldModel:           modelName,
			api.ModelFieldBaseURL:         baseURL,
			api.ModelFieldAPIKey:          apiKey,
			api.ModelFieldContextWindow:   ctxWin,
			api.ModelFieldReasoningEffort: reasoning,
			api.ModelFieldVision:          strconv.FormatBool(vision),
		}
		saved, err := store.UpsertModelPreset(preset, fields)
		if err != nil {
			fmt.Fprintf(p.out, "  Failed to save model preset: %v\n", err)
			retry, retryErr := p.promptYesNo("Re-enter model fields?", true)
			if retryErr != nil {
				return nil, retryErr
			}
			if !retry {
				return nil, err
			}
			defModelName = modelName
			defBaseURL = baseURL
			defCtxWin = ctxWin
			defReasoning = reasoning
			defVision = vision
			existingAPIKey = apiKey
			continue
		}
		fmt.Fprintf(p.out, "  Saved model preset %q (%s / %s).\n", preset, apiType, modelName)
		return saved, nil
	}
}

func promptInitAPIKey(p *initPrompter, existing string) (string, error) {
	for {
		var line string
		var err error
		if existing != "" {
			line, err = p.promptSecret("API key (literal or ${ENV_VAR}) [keep existing]: ")
		} else {
			line, err = p.promptSecret("API key (literal or ${ENV_VAR}): ")
		}
		if err != nil {
			return "", err
		}
		val := strings.TrimSpace(line)
		if val == "" && existing != "" {
			val = existing
		}
		if val == "" {
			fmt.Fprintln(p.out, "  API key is required.")
			continue
		}
		if val == gateway.PlaceholderAPIKey {
			fmt.Fprintf(p.out, "  API key must not use placeholder %q.\n", gateway.PlaceholderAPIKey)
			continue
		}
		return val, nil
	}
}

func promptInitContextWindow(p *initPrompter, def string) (string, error) {
	for {
		val, err := p.promptDefault("Context window", def)
		if err != nil {
			return "", err
		}
		n, convErr := strconv.Atoi(strings.TrimSpace(val))
		if convErr != nil || n <= 0 {
			fmt.Fprintf(p.out, "  Context window must be a positive integer, got %q.\n", val)
			continue
		}
		return strconv.Itoa(n), nil
	}
}

func runInitIMWizard(p *initPrompter, imStore *im.Store, targetAgent string) error {
	types := imStore.IMTypes()
	if len(types) == 0 {
		return fmt.Errorf("no IM platform types registered")
	}
	typeNames := make([]string, len(types))
	specByType := make(map[string]api.IMTypeSpec, len(types))
	for i, spec := range types {
		typeNames[i] = spec.Type
		specByType[spec.Type] = spec
	}
	platformPrompt := fmt.Sprintf("Platform (%s)", strings.Join(typeNames, " / "))
	platformChoices := strings.Join(typeNames, " or ")

	fmt.Fprintf(p.out, "IM channel configuration (binding to agent %q):\n", targetAgent)
	for {
		var selectedSpec api.IMTypeSpec
		for {
			val, err := p.promptDefault(platformPrompt, types[0].Type)
			if err != nil {
				return err
			}
			val = strings.ToLower(strings.TrimSpace(val))
			spec, ok := specByType[val]
			if !ok {
				fmt.Fprintf(p.out, "  Unsupported platform %q (choose %s).\n", val, platformChoices)
				continue
			}
			selectedSpec = spec
			break
		}

		chName, err := p.promptOptionalDefault("Channel name (optional, Enter to auto-generate)", "")
		if err != nil {
			return err
		}

		fields := map[string]string{
			api.IMFieldType:    selectedSpec.Type,
			api.IMFieldEnabled: "true",
		}
		for _, field := range selectedSpec.Fields {
			if field.Key == api.IMFieldEnabled {
				continue
			}
			promptLabel := strings.TrimSpace(field.Prompt)
			if promptLabel == "" {
				promptLabel = strings.TrimSpace(field.Label)
			}
			if promptLabel == "" {
				promptLabel = field.Key
			}
			var val string
			switch {
			case field.Key == api.IMFieldAllowUsers:
				val, err = p.promptOptionalDefault(promptLabel, field.Default)
			case field.Secret:
				for {
					val, err = p.promptSecret(promptLabel + ": ")
					if err != nil {
						return err
					}
					val = strings.TrimSpace(val)
					if field.Required && val == "" {
						fmt.Fprintf(p.out, "  %s is required.\n", promptLabel)
						continue
					}
					break
				}
			case field.Required:
				val, err = p.promptRequired(promptLabel)
			default:
				val, err = p.promptOptionalDefault(promptLabel, field.Default)
			}
			if err != nil {
				return err
			}
			fields[field.Key] = val
		}

		savedName, _, err := imStore.SaveIMChannelDetail(targetAgent, chName, fields, true)
		if err != nil {
			fmt.Fprintf(p.out, "  Failed to save IM channel: %v\n", err)
			retry, retryErr := p.promptYesNo("Re-enter IM channel?", true)
			if retryErr != nil {
				return retryErr
			}
			if !retry {
				return nil
			}
			continue
		}
		fmt.Fprintf(p.out, "  Saved IM channel %q (%s) bound to agent %q.\n", savedName, selectedSpec.Type, targetAgent)
		return nil
	}
}

type initPrompter struct {
	in  io.Reader
	r   *bufio.Reader
	out io.Writer
}

func (p *initPrompter) promptSecret(label string) (string, error) {
	if f, ok := p.in.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		fmt.Fprint(p.out, label)
		raw, err := term.ReadPassword(int(f.Fd()))
		fmt.Fprintln(p.out)
		if err != nil {
			return "", err
		}
		return strings.TrimRight(string(raw), "\r\n"), nil
	}
	return p.promptLine(label)
}

func (p *initPrompter) promptLine(label string) (string, error) {
	fmt.Fprint(p.out, label)
	line, err := p.r.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	if errors.Is(err, io.EOF) && line == "" {
		return "", fmt.Errorf("init aborted: unexpected end of input")
	}
	return strings.TrimRight(line, "\r\n"), nil
}

func (p *initPrompter) promptDefault(label, def string) (string, error) {
	prompt := fmt.Sprintf("%s [%s]: ", label, def)
	if def == "" {
		prompt = fmt.Sprintf("%s: ", label)
	}
	line, err := p.promptLine(prompt)
	if err != nil {
		return "", err
	}
	val := strings.TrimSpace(line)
	if val == "" {
		return def, nil
	}
	return val, nil
}

func (p *initPrompter) promptOptionalDefault(label, def string) (string, error) {
	return p.promptDefault(label, def)
}

func (p *initPrompter) promptRequiredDefault(label, def string) (string, error) {
	for {
		val, err := p.promptDefault(label, def)
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(val) == "" {
			fmt.Fprintf(p.out, "  %s is required.\n", label)
			continue
		}
		return strings.TrimSpace(val), nil
	}
}

func (p *initPrompter) promptRequired(label string) (string, error) {
	return p.promptRequiredDefault(label, "")
}

func (p *initPrompter) promptYesNo(label string, def bool) (bool, error) {
	hint := "y/N"
	if def {
		hint = "Y/n"
	}
	for {
		line, err := p.promptLine(fmt.Sprintf("%s [%s]: ", label, hint))
		if err != nil {
			return false, err
		}
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "":
			return def, nil
		case "y", "yes", "true", "1":
			return true, nil
		case "n", "no", "false", "0":
			return false, nil
		default:
			fmt.Fprintln(p.out, "  Please answer y or n.")
		}
	}
}
