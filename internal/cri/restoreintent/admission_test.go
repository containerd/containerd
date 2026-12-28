package restoreintent

import "testing"

func TestValidateProfileAdmission(t *testing.T) {
	base := ProfileAdmission{LogicalTemplate: LogicalX86Template, ProfileID: ProfileIntelT2, Architecture: "amd64", CPUTemplate: "T2", Firecracker: "1.7.0", Status: "verified", Evidence: "sha256:evidence"}
	if err := ValidateProfileAdmission(base, TargetProfile{Architecture: "amd64", CPUTemplate: "T2", Firecracker: "1.7.0"}); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*ProfileAdmission){
		"arm mismatch": func(p *ProfileAdmission) { p.Architecture = "arm64" },
		"blocked":      func(p *ProfileAdmission) { p.Status = "candidate" },
		"bom mismatch": func(p *ProfileAdmission) { p.Firecracker = "1.12.1" },
	} {
		t.Run(name, func(t *testing.T) {
			p := base
			mutate(&p)
			if err := ValidateProfileAdmission(p, TargetProfile{Architecture: "amd64", CPUTemplate: "T2", Firecracker: "1.7.0"}); err == nil {
				t.Fatal("incompatible profile accepted")
			}
		})
	}
}
