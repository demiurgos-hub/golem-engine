package codegen

import (
	"embed"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"text/template"

	"github.com/demiurgos-hub/golem-engine/schema"
)

//go:embed templates/*/*.tmpl
var templateFS embed.FS

// bakeLog receives progress lines; nil means os.Stdout at write time. Check
// silences it while rendering into its scratch tree. bakeMu serializes bakes
// so the swap cannot leak into a concurrent Bake.
var (
	bakeMu  sync.Mutex
	bakeLog io.Writer
)

func logf(format string, args ...any) {
	w := bakeLog
	if w == nil {
		w = os.Stdout
	}
	fmt.Fprintf(w, format, args...)
}

// Bake is the main entry point: reads golem.yaml + schemas, generates all output files.
func Bake(projectRoot string) error {
	bakeMu.Lock()
	defer bakeMu.Unlock()
	return bake(projectRoot, func(*schema.Config) (string, error) { return projectRoot, nil })
}

// bake reads every input relative to projectRoot and writes every output to the
// same relative location under the root returned by output. output runs once,
// after all inputs are loaded and validated and before the first write, so
// Check can create its scratch tree only when generation can proceed (schema
// loading may still terminate the process through log.Fatal).
func bake(projectRoot string, output func(*schema.Config) (string, error)) error {
	cfg, err := schema.LoadConfig(projectRoot)
	if err != nil {
		return err
	}
	if err := validateThrelteIntegration(projectRoot, cfg); err != nil {
		return err
	}

	typesDir := filepath.Join(projectRoot, cfg.TypesSchema)
	customTypesList, err := schema.LoadCustomTypes(typesDir)
	if err != nil {
		return err
	}
	customTypesMap := make(map[string]schema.CustomTypeData, len(customTypesList))
	for _, ct := range customTypesList {
		customTypesMap[ct.Name] = ct
	}

	schemasDir := filepath.Join(projectRoot, cfg.EntitySchemas)
	entities, err := schema.LoadSchemas(schemasDir, cfg.Simulation.Dimensions, customTypesMap)
	if err != nil {
		return err
	}

	if err := schema.ValidateEntityColliders(entities, cfg.ResolvedCollision); err != nil {
		return err
	}

	commandsDir := filepath.Join(projectRoot, cfg.CommandSchemas)
	commands, err := schema.LoadCommands(commandsDir, customTypesMap)
	if err != nil {
		return err
	}

	if err := schema.ValidateCommands(commands, entities); err != nil {
		return err
	}
	workerCommands, err := schema.LoadWorkerCommands(filepath.Join(projectRoot, cfg.WorkerCommandSchemas), customTypesMap, entities, commands)
	if err != nil {
		return err
	}

	worldDir := filepath.Join(projectRoot, cfg.WorldSchema)
	worldTypes, err := schema.LoadWorldSchemas(worldDir, customTypesMap)
	if err != nil {
		return err
	}

	eventsDir := filepath.Join(projectRoot, cfg.EventSchemas)
	events, err := schema.LoadEvents(eventsDir, customTypesMap)
	if err != nil {
		return err
	}

	if err := schema.ValidateEvents(events, entities); err != nil {
		return err
	}
	protoData, err := schema.ResolveProtoData(cfg, entities, commands, worldTypes, customTypesList, events)
	if err != nil {
		return err
	}
	contentData, err := schema.LoadContent(projectRoot, cfg.Content, entities)
	if err != nil {
		return err
	}
	var protocolConstantSets []schema.ProtocolConstantSetData
	if cfg.ProtocolConstants != "" {
		constantsPath := cfg.ProtocolConstants
		if !filepath.IsAbs(constantsPath) {
			constantsPath = filepath.Join(projectRoot, constantsPath)
		}
		protocolConstantSets, err = schema.LoadProtocolConstants(constantsPath)
		if err != nil {
			return err
		}
	}
	var contentCode []byte
	if integration, ok := cfg.Integrations["go-server"]; ok && (contentData != nil || len(workerCommands) != 0) {
		names := goServerNames(protoData, protocolConstantSets)
		if err := claimWorkerCommandNames(names, workerCommands); err != nil {
			return err
		}
		if contentData != nil {
			contentPackage := integration.Package
			if contentPackage == "" {
				contentPackage = integrationSpecs["go-server"].defaultPackage
			}
			contentCode, err = renderGoContent(contentData, contentPackage, names)
			if err != nil {
				return err
			}
		}
	}

	for _, wt := range worldTypes {
		if wt.Source == nil || wt.Source.Format != "catalog" {
			continue
		}
		catalogPath := filepath.Join(projectRoot, wt.Source.File)
		keyType := ""
		if wt.Catalog != nil && wt.Catalog.Key != nil {
			keyType = wt.Catalog.Key.ProtoType
		}
		if err := schema.ValidateCatalogKeys(catalogPath, wt.Source.Key, keyType); err != nil {
			return fmt.Errorf("catalog %s: %w", wt.Source.File, err)
		}
	}

	outputRoot, err := output(cfg)
	if err != nil {
		return err
	}
	if err := generateProto(outputRoot, cfg, protoData); err != nil {
		return err
	}

	protoData.ProtocolConstantSets = protocolConstantSets

	// Populate each entity's Events field with events that target it.
	entityEventMap := make(map[string][]schema.EventData, len(entities))
	for _, ev := range events {
		if ev.EntityType != "" {
			entityEventMap[ev.EntityType] = append(entityEventMap[ev.EntityType], ev)
		}
	}

	for integName, integCfg := range cfg.Integrations {
		integ, err := GetIntegration(integName)
		if err != nil {
			return err
		}

		spec := integrationSpecs[integName]
		golemImport := integCfg.GolemImport
		if golemImport == "" {
			golemImport = spec.defaultImport
		}
		goPackage := integCfg.Package
		if goPackage == "" {
			goPackage = spec.defaultPackage
		}
		// Template-only decorations must not leak to another target or into the
		// resolved schema descriptors shared by codec generators.
		entities := append([]schema.EntityData(nil), entities...)

		for i := range entities {
			entities[i].Events = entityEventMap[entities[i].Name]
			entities[i].ProtocolImport = integCfg.ProtocolImport
			entities[i].GolemImport = golemImport
			if spec.defaultPackage != "" {
				entities[i].GoPackage = goPackage
			} else {
				entities[i].GoPackage = ""
			}

		}

		sd := schema.SharedData{
			ProtocolImport:          integCfg.ProtocolImport,
			GolemImport:             golemImport,
			GoPackage:               goPackage,
			Dimensions:              cfg.Simulation.Dimensions,
			Is3D:                    cfg.Simulation.Dimensions == 3,
			Collision:               cfg.ResolvedCollision,
			Content:                 contentData,
			Entities:                entities,
			Commands:                commands,
			WorldTypes:              worldTypes,
			Events:                  events,
			CustomTypes:             customTypesList,
			WorldCatalogCustomTypes: schema.WorldCatalogCustomTypeNames(worldTypes),
			Fingerprint:             ComputeSchemaFingerprint(entities),
		}
		if integName == "go-server" {
			sd.WorkerCommands = workerCommands
		}

		for _, output := range selectIntegrationOutputs(integName, sd) {
			switch output.role {
			case entityOutput:
				if err := generateIntegration(outputRoot, integCfg, integ, entities[output.entityIndex]); err != nil {
					return err
				}
			case sharedOutput:
				if err := generateShared(outputRoot, integCfg, integ, sd, SharedTemplateEntry{Template: output.template, File: output.file}); err != nil {
					return err
				}
			case contentCodeOutput, contentBundleOutput:
				data := contentCode
				if output.role == contentBundleOutput {
					data = contentData.BundleJSON
				}
				path := filepath.Join(outputRoot, integCfg.Out, output.file)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					return err
				}
				if err := os.WriteFile(path, data, 0o644); err != nil {
					return fmt.Errorf("writing %s: %w", output.file, err)
				}
			}
		}

		if integ.GenerateExtra != nil {
			outDir := filepath.Join(outputRoot, integCfg.Out)
			if err := integ.GenerateExtra(outDir, golemImport, goPackage, entities, commands, worldTypes, events, protoData); err != nil {
				return err
			}
		}

		if integ.Finalize != nil {
			outDir := filepath.Join(outputRoot, integCfg.Out)
			// Toolchain lookup stays on projectRoot. A mirrored finalizer also
			// resolves packages as if its sources were in the project output.
			if outputRoot != projectRoot && spec.finalizeMirrored != nil {
				err = spec.finalizeMirrored(projectRoot, outDir, filepath.Join(projectRoot, integCfg.Out))
			} else {
				err = integ.Finalize(projectRoot, outDir)
			}
			if err != nil {
				return err
			}
			logf("  finalized %s in %s\n", integName, integCfg.Out)
		}
	}

	commandSummary := fmt.Sprintf("%d command(s)", len(commands))
	if _, server := cfg.Integrations["go-server"]; server && len(workerCommands) != 0 {
		commandSummary = fmt.Sprintf("%d player command(s), %d Worker command(s)", len(commands), len(workerCommands))
	}
	logf("golem-bake: generated code for %d entity type(s), %s, %d world type(s), %d event(s), %d custom type(s), and %d protocol constant set(s)\n", len(entities), commandSummary, len(worldTypes), len(events), len(customTypesList), len(protocolConstantSets))
	return nil
}

func generateProto(outputRoot string, cfg *schema.Config, data schema.ProtoTemplateData) error {
	t, err := loadEmbeddedTemplate("templates/proto/entities.proto.tmpl")
	if err != nil {
		return err
	}
	outPath := filepath.Join(outputRoot, cfg.Proto.Out)
	if err := writeTemplate(outPath, t, data); err != nil {
		return err
	}
	logf("  wrote %s\n", outPath)
	return nil
}

func generateShared(outputRoot string, integCfg schema.IntegrationConfig, integ Integration, sd schema.SharedData, st SharedTemplateEntry) error {
	t, err := loadEmbeddedTemplate("templates/" + st.Template)
	if err != nil {
		return err
	}
	outDir := filepath.Join(outputRoot, integCfg.Out)
	outPath := filepath.Join(outDir, st.File)

	if err := writeTemplate(outPath, t, sd); err != nil {
		return err
	}
	logf("  wrote %s\n", outPath)

	if integ.PostProcess != nil {
		if err := integ.PostProcess(outPath); err != nil {
			return err
		}
	}
	return nil
}

func generateIntegration(outputRoot string, integCfg schema.IntegrationConfig, integ Integration, ent schema.EntityData) error {
	t, err := loadEmbeddedTemplate("templates/" + integ.Template)
	if err != nil {
		return err
	}
	outDir := filepath.Join(outputRoot, integCfg.Out)
	outPath := filepath.Join(outDir, integ.FileNamer(ent.Name))

	if err := writeTemplate(outPath, t, ent); err != nil {
		return err
	}
	logf("  wrote %s\n", outPath)

	if integ.PostProcess != nil {
		if err := integ.PostProcess(outPath); err != nil {
			return err
		}
	}
	return nil
}

func loadEmbeddedTemplate(path string) (*template.Template, error) {
	funcs := template.FuncMap{
		"FullStateProjection":  goFullStateProjection,
		"OwnedCopy":            goOwnedCopy,
		"ElemCopy":             goElemCopy,
		"NeedsAtomicImport":    goNeedsAtomicImport,
		"NeedsMathImport":      goNeedsMathImport,
		"IsAtomicScalar32":     goIsAtomicScalar32,
		"AtomicScalarLoad":     goAtomicScalarLoad,
		"AtomicScalarStore":    goAtomicScalarStore,
		"HasDirectScalarDelta":      goHasDirectScalarDelta,
		"HasFixedScalarDelta":       goHasFixedScalarDelta,
		"FixedScalarDeltaMaxBytes":  goFixedScalarDeltaMaxBytes,
		"FixedCompactDeltaMaxBytes": goFixedCompactDeltaMaxBytes,
		"ProtoTagBytes":             goProtoTagBytes,
		"ScalarWireType":            scalarWireType,
		"GoAppendMethod":            goAppendMethod,
		"GoPutMethod":               goPutMethod,
		"LowerFirst":           schema.LcFirst,
		"Quote":                func(s string) string { return fmt.Sprintf("%q", s) },
		"Add": func(values ...int) int {
			sum := 0
			for _, v := range values {
				sum += v
			}
			return sum
		},
		"WorkerCloneHelpers": goWorkerCloneHelpers,
	}
	paths := []string{path}
	if path == "templates/go_server/shared.go.tmpl" {
		paths = append(paths, "templates/go_server/worker_commands.go.tmpl")
	}
	t, err := template.New(filepath.Base(path)).Funcs(funcs).ParseFS(templateFS, paths...)
	if err != nil {
		return nil, fmt.Errorf("parsing template %s: %w", path, err)
	}
	return t, nil
}

func goIsAtomicScalar32(v schema.VarInfo) bool {
	return !v.IsRepeated && !v.IsMap && !v.IsBytes() && !v.IsCustom && (v.GoType == "int32" || v.GoType == "uint32")
}

func goNeedsAtomicImport(e schema.EntityData) bool {
	if !e.Is3D {
		return true
	}
	for _, v := range e.TickVars {
		if goIsAtomicScalar32(v) {
			return true
		}
	}
	return false
}

func goNeedsMathImport(e schema.EntityData) bool {
	return !e.Is3D
}

func goAtomicScalarLoad(v schema.VarInfo) string {
	if v.GoType == "uint32" {
		return "LoadUint32"
	}
	return "LoadInt32"
}

func goAtomicScalarStore(v schema.VarInfo) string {
	if v.GoType == "uint32" {
		return "StoreUint32"
	}
	return "StoreInt32"
}

func goHasDirectScalarDelta(e schema.EntityData) bool {
	for _, v := range e.TickVars {
		if v.IsRepeated || v.IsMap || v.IsCustom {
			return false
		}
	}
	return true
}

func goHasFixedScalarDelta(e schema.EntityData) bool {
	for _, v := range e.TickVars {
		if v.IsRepeated || v.IsMap || v.IsCustom || v.ProtoType == "string" || v.ProtoType == "bytes" {
			return false
		}
	}
	return true
}

func goProtoTagBytes(field, wireType int) []byte {
	v := uint64(field<<3 | wireType)
	var out []byte
	for v > 0x7f {
		out = append(out, byte(v&0x7f)|0x80)
		v >>= 7
	}
	return append(out, byte(v))
}

func goFixedScalarDeltaMaxBytes(e schema.EntityData) int {
	// 20 outer framing header + 11 entityID + 5 posX + 5 posY + (5 posZ if 3D) + 12 revision.
	total := 20 + 11 + 5 + 5 + 12
	if e.Is3D {
		total += 5
	}
	for _, v := range e.TickVars {
		total += len(goProtoTagBytes(v.ProtoTag, scalarWireType(v.ProtoType)))
		switch v.ProtoType {
		case "bool":
			total += 1
		case "float":
			total += 4
		case "double":
			total += 8
		default:
			total += 10
		}
	}
	return total
}

func goFixedCompactDeltaMaxBytes(e schema.EntityData) int {
	// 10 entityID + 10 revision + 10 mask + 5 posX + 5 posY + (5 posZ if 3D).
	total := 10 + 10 + 10 + 5 + 5
	if e.Is3D {
		total += 5
	}
	for _, v := range e.TickVars {
		total += len(goProtoTagBytes(v.ProtoTag, scalarWireType(v.ProtoType)))
		switch v.ProtoType {
		case "bool":
			total += 1
		case "float":
			total += 4
		case "double":
			total += 8
		default:
			total += 10
		}
	}
	return total
}

func goAppendMethod(protoType string) string {
	return "Append" + goWriterMethod[protoType]
}

func goPutMethod(protoType string) string {
	return "Put" + goWriterMethod[protoType]
}

func writeTemplate(path string, t *template.Template, data any) error {
	if path != "" && strings.Contains(path, `\`) {
		path = filepath.Clean(path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("creating dir for %s: %w", path, err)
	}
	f, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("creating %s: %w", path, err)
	}
	defer f.Close()
	if err := t.Execute(f, data); err != nil {
		return fmt.Errorf("executing template for %s: %w", path, err)
	}
	return nil
}
