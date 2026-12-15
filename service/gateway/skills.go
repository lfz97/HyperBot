package gateway

import (
	"embed"
	"fmt"

	"HyperBot/service/engine"

	"trpc.group/trpc-go/trpc-agent-go/skill"
)

//go:embed builtinskills
var builtinSkillsFS embed.FS

var adminBuiltinSkills = mustLoadAdminBuiltinSkills()

func mustLoadAdminBuiltinSkills() skill.Repository {
	repo, err := engine.NewEmbedSkillRepo(builtinSkillsFS, "builtinskills")
	if err != nil {
		panic(fmt.Sprintf("load admin builtin skills: %v", err))
	}
	return repo
}
