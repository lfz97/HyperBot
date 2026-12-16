package gateway

import (
	"embed"
	"fmt"

	"HyperBot/service/engine"

	"trpc.group/trpc-go/trpc-agent-go/skill"
)

//go:embed builtinskills
var builtinSkillsFS embed.FS

var hostBuiltinSkills = mustLoadHostBuiltinSkills()

func mustLoadHostBuiltinSkills() skill.Repository {
	repo, err := engine.NewEmbedSkillRepo(builtinSkillsFS, "builtinskills")
	if err != nil {
		panic(fmt.Sprintf("load host builtin skills: %v", err))
	}
	return repo
}
