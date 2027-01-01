package schema

import (
	"fmt"
	"log"
	"os"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// SchemaFile is the YAML model for one entity schema (e.g. schemas/entities/player.yaml).
type SchemaFile struct {
	Entity                  string        `yaml:"entity"`
	Tag                     *int          `yaml:"tag"`                       // optional EntityUpdate state tag; delta uses tag+1
	Global                  bool          `yaml:"global"`                    // true = always replicated to every client (bypasses FOI)
	Persistent              *bool         `yaml:"persistent,omitempty"`      // nil = default true; false = omit from snapshots
	Collider                *ColliderDef  `yaml:"collider,omitempty"`        // optional; bake-time / runtime only (not on the wire)
	MovementSample          *MovementSpec `yaml:"movement_sample,omitempty"` // presence includes native position
	MovementReplicationRate MovementRate  `yaml:"movement_replication_rate,omitempty"`
	// SnapshotReuse lets snapshot captures reuse the encoded state of an
	// unchanged entity of this type (golem.ServerConfig.ReuseSnapshotRecords).
	// Only persistent types may set it; their generated code then copies
	// bytes, lists, dicts and custom values at every public boundary.
	SnapshotReuse bool                    `yaml:"snapshot_reuse,omitempty"`
	Vars          map[string]SchemaVarDef `yaml:"vars"`
}

// SchemaVarDef defines a single synced variable in a schema.
type SchemaVarDef struct {
	Type       string `yaml:"type"`
	Sync       string `yaml:"sync"`                 // "tick" (default) or "once"
	Tag        int    `yaml:"tag"`                  // required user-slot index (1-based); proto field = Tag + 3 for entity vars
	Visibility string `yaml:"visibility,omitempty"` // empty/"all" = public; "owner" = owner-only replication
	Physics    string `yaml:"physics,omitempty"`    // explicit optional binding to accepted physics state
}

// VarInfo holds all computed metadata for a single synced variable across languages.
type VarInfo struct {
	Collection    *CollectionInfo
	CSPresence    CSDeltaPresence
	SnakeName     string
	GoName        string
	FieldName     string
	GoType        string
	ProtoType     string
	ProtoHelper   string
	TSType        string
	TSDefault     string
	TSPublicName  string
	TSPrivateName string
	TSProtoField  string
	CSType        string
	CSDefault     string
	CSPublicName  string
	CSPrivateName string
	CSProtoField  string
	UserTag       int // user-facing tag from YAML (1-based slot index)
	ProtoTag      int // wire-format field number (UserTag + per-type offset)
	BitIndex      int
	Sync          string
	OwnerOnly     bool   // true when visibility: owner — replicated only to the owning session
	Physics       string // optional physics component role; does not alter wire layout
	// IsCustom marks a var holding one value of a custom type (ProtoType,
	// GoType, TSType and CSType are the type name; CustomType resolves it).
	IsCustom   bool
	CustomType *CustomTypeData
	// Collection fields (non-zero when IsRepeated or IsMap is true)
	IsRepeated      bool
	IsMap           bool
	MapKeyProtoType string // e.g. "string" — key type for dict
	ElemProtoType   string // element proto type name (scalar or custom type name)
	ElemIsCustom    bool   // true when ElemProtoType refers to a CustomTypeData
	ElemGoType      string // Go type of collection element (e.g. "Item" or "int32")
	MapKeyGoType    string // Go type of map key (e.g. "string")
	ElemTSType      string // TS type of collection element (e.g. "Item" or "number")
	MapKeyTSType    string // TS type of map key (e.g. "string")
	ElemCSType      string // C# type of collection element (e.g. "Item" or "int")
	MapKeyCSType    string // C# type of map key (e.g. "string")
}

// IsBytes reports whether the var is a single bytes value (not a list or
// dict of bytes). Go templates compare and copy it with the bytes package,
// since Go slices cannot be compared with ==.
func (v VarInfo) IsBytes() bool {
	return v.ProtoType == "bytes" && !v.IsRepeated && !v.IsMap
}

// TSConvert returns the expression to read this field from a proto message variable.
func (v VarInfo) TSConvert(src string) string {
	if v.ProtoType == "int64" || v.ProtoType == "sint64" || v.ProtoType == "uint64" {
		return fmt.Sprintf("Number(%s.%s)", src, v.TSProtoField)
	}
	return fmt.Sprintf("%s.%s", src, v.TSProtoField)
}

// CSConvert returns the expression to read this field from a generated C# proto model.
func (v VarInfo) CSConvert(src string) string {
	return fmt.Sprintf("%s.%s", src, v.CSProtoField)
}

// EntityData is the fully-resolved template data for one entity type.
type EntityData struct {
	Wire                                  *EntityWireLayout
	Name                                  string
	UpdateTag                             int // optional EntityUpdate state tag; delta uses UpdateTag+1
	LowerName                             string
	Dimensions                            int
	Is3D                                  bool
	Global                                bool          // always replicated to every client (bypasses FOI)
	Persistent                            bool          // false = omit this entity type from world snapshots
	SnapshotReuse                         bool          // generated entity implements snapshot.ReusableRecord
	Collider                              *ColliderData // optional schema collider; not part of wire/snapshot state
	MovementReplicationRate               int           // server-only default Hz, zero disables scheduling
	PositionMask, RotationMask, StateMask uint64
	RotationKind                          string
	RotationFields                        []VarInfo           // in authored component order
	MovementMask                          uint64              // public movement fields, including position, or zero when disabled
	Physics                               *PhysicsBindingData // optional physics writer bindings to ordinary explicit vars
	AllVars                               []VarInfo
	TickVars                              []VarInfo
	OnceVars                              []VarInfo
	UsedCustomTypes                       []CustomTypeData // deduplicated custom types referenced by this entity's vars
	CustomTypeNames                       []string         // deduplicated custom type names referenced by this entity's vars
	Events                                []EventData      // server events targeting this entity type
	ProtocolImport                        string
	GolemImport                           string
	GoPackage                             string // Go package name for generated *_synced.go (e.g. "generated")
}

// HasOwnerVars reports whether any var uses visibility: owner.
func (ed EntityData) HasOwnerVars() bool {
	for _, v := range ed.AllVars {
		if v.OwnerOnly {
			return true
		}
	}
	return false
}

// CustomVarTypes returns the custom types held by single custom-type vars of
// any entity, with every custom type they nest, in first-use order. The
// generated Go codec gives each a golemEqual method for change detection.
func CustomVarTypes(entities []EntityData) []CustomTypeData {
	var out []CustomTypeData
	seen := map[string]bool{}
	var visit func(ct CustomTypeData)
	visit = func(ct CustomTypeData) {
		if seen[ct.Name] {
			return
		}
		seen[ct.Name] = true
		out = append(out, ct)
		for _, f := range ct.Fields {
			switch {
			case f.IsCustom && f.Custom != nil:
				visit(*f.Custom)
			case f.ElemIsCustom && f.Collection != nil && f.Collection.CustomType != nil:
				visit(*f.Collection.CustomType)
			}
		}
	}
	for _, ed := range entities {
		for _, v := range ed.AllVars {
			if v.IsCustom && v.CustomType != nil {
				visit(*v.CustomType)
			}
		}
	}
	return out
}

// NeedsOwnedCopy reports whether a var of an opted-in snapshot_reuse type is
// copied at the type's public boundaries beyond what a value copy does: a
// list, a dict or a custom type value. Bytes have their own copying.
func (v VarInfo) NeedsOwnedCopy() bool { return v.IsRepeated || v.IsMap || v.IsCustom }

// HasOwnedState reports whether the generated Go server entity keeps
// internal shared forms of FullState and FlushDelta for serialization, with
// the public ones returning copies: when it has bytes vars, or opts into
// snapshot_reuse with list, dict or custom type vars.
func (ed EntityData) HasOwnedState() bool {
	if ed.HasBytesVars() {
		return true
	}
	if !ed.SnapshotReuse {
		return false
	}
	for _, v := range ed.AllVars {
		if v.NeedsOwnedCopy() {
			return true
		}
	}
	return false
}

// SnapshotReuseCloneTypes returns the custom types that vars of opted-in
// snapshot_reuse entities hold (single values, list elements, dict values),
// with every custom type they nest, in first-use order; the generated Go
// codec gives each a golemClone method. It returns nil, and the codec emits
// no clone helpers, when no opted-in entity has a list, dict or custom var.
func SnapshotReuseCloneTypes(entities []EntityData) []CustomTypeData {
	var out []CustomTypeData
	seen := map[string]bool{}
	var visit func(ct CustomTypeData)
	visit = func(ct CustomTypeData) {
		if seen[ct.Name] {
			return
		}
		seen[ct.Name] = true
		out = append(out, ct)
		for _, f := range ct.Fields {
			switch {
			case f.IsCustom && f.Custom != nil:
				visit(*f.Custom)
			case f.Collection != nil && f.Collection.CustomType != nil:
				visit(*f.Collection.CustomType)
			}
		}
	}
	for _, ed := range entities {
		if !ed.SnapshotReuse {
			continue
		}
		for _, v := range ed.AllVars {
			switch {
			case v.IsCustom && v.CustomType != nil:
				visit(*v.CustomType)
			case v.Collection != nil && v.Collection.CustomType != nil:
				visit(*v.Collection.CustomType)
			}
		}
	}
	return out
}

// NeedsCloneHelpers reports whether some opted-in snapshot_reuse entity has
// a list, dict or custom var, so the Go codec emits its _golemCopy*, _golemClone*
// and _golemCloneCustom* helpers.
func NeedsCloneHelpers(entities []EntityData) bool {
	for _, ed := range entities {
		if ed.SnapshotReuse {
			for _, v := range ed.AllVars {
				if v.NeedsOwnedCopy() {
					return true
				}
			}
		}
	}
	return false
}

// HasCustomVars reports whether any var holds a single custom type value.
func (ed EntityData) HasCustomVars() bool {
	for _, v := range ed.AllVars {
		if v.IsCustom {
			return true
		}
	}
	return false
}

// HasBytesVars reports whether any var is a single bytes value, so the
// generated Go server entity imports the bytes package.
func (ed EntityData) HasBytesVars() bool {
	for _, v := range ed.AllVars {
		if v.IsBytes() {
			return true
		}
	}
	return false
}

// EntityUpdateField is one oneof entry in the generated EntityUpdate message.
type EntityUpdateField struct {
	MessageType string
	SnakeName   string
	Tag         int
}

// WorldSchemaFile is the YAML model for one world data type (e.g. schemas/world/zone.yaml).
type WorldSchemaFile struct {
	World  string                   `yaml:"world"`
	Tag    int                      `yaml:"tag"` // optional WorldUpdate oneof tag (≥1); all-or-nothing across world schemas
	Fields map[string]WorldFieldDef `yaml:"fields"`
	Source *WorldSourceDef          `yaml:"source"` // optional; links to a Tiled or LDtk file
}

// WorldFieldDef defines a single field in a world data schema.
type WorldFieldDef struct {
	Type string `yaml:"type"`
}

// WorldSourceDef links a world schema to a Tiled (.tmj), LDtk (.ldtk), or catalog YAML file.
// When present, bake reads the file at code-generation time to validate it exists,
// and generates a LoadXxxData() helper that populates the struct at server startup.
type WorldSourceDef struct {
	Format    string            `yaml:"format"`     // "tiled", "ldtk", or "catalog"
	File      string            `yaml:"file"`       // path to the source file, relative to project root
	Extract   []WorldExtractDef `yaml:"extract"`    // tiled/ldtk only: custom map properties to expose as typed proto fields
	URLPrefix string            `yaml:"url_prefix"` // tiled/ldtk only: emit map_url string instead of bytes tile_data
	Type      string            `yaml:"type"`       // catalog only: custom type name (from schemas/types/)
	Key       string            `yaml:"key"`        // catalog only: field on Type to use as map key; absent = list
}

// WorldExtractDef declares one custom map property to extract as a typed proto field.
type WorldExtractDef struct {
	Name string `yaml:"name"` // property name (snake_case)
	Type string `yaml:"type"` // proto scalar type (e.g. "int32", "float", "string")
}

// WorldFieldInfo holds computed metadata for a single world data field across languages.
type WorldFieldInfo struct {
	Collection   *CollectionInfo
	SnakeName    string
	GoName       string
	FieldName    string // camelCase
	GoType       string
	ProtoType    string
	TSType       string
	TSDefault    string
	TSProtoField string
	CSType       string
	CSDefault    string
	CSProtoField string
	ProtoTag     int
	// Collection fields (non-zero when IsRepeated or IsMap is true)
	IsRepeated      bool
	IsMap           bool
	MapKeyProtoType string
	MapKeyGoType    string
	MapKeyTSType    string
	MapKeyCSType    string
	ElemProtoType   string
	ElemIsCustom    bool
	ElemGoType      string
	ElemTSType      string
	ElemCSType      string
}

// WorldTypeData is the fully-resolved template data for one world data type.
type WorldTypeData struct {
	Catalog        *CatalogInfo
	Name           string // PascalCase, e.g. "Zone"
	DataName       string // Name + "Data", e.g. "ZoneData"
	SnakeName      string // snake_case of DataName, e.g. "zone_data"
	LowerName      string // lcFirst of Name, e.g. "zone"
	UpdateTag      int    // WorldUpdate oneof tag (≥1); set by LoadWorldSchemas
	Fields         []WorldFieldInfo
	Source         *WorldSourceDef // non-nil when the schema has a source: block
	ProtocolImport string
	GolemImport    string
	// Catalog-specific fields (non-zero when IsCatalog is true)
	IsCatalog        bool
	CatalogKeyField  string // snake_case field name used as map key; empty = list
	CatalogKeyTSType string // TS type of the key field (e.g. "number"), for generated helpers
	CatalogKeyCSType string // C# type of the key field (e.g. "int"), for generated helpers
	CatalogItemType  string // custom type name (e.g. "Item"), for generated helpers
}

// WorldUpdateField is one oneof entry in the generated WorldUpdate message.
type WorldUpdateField struct {
	MessageType string // e.g. "ZoneData"
	SnakeName   string // e.g. "zone_data"
	Tag         int
}

// ProtoTemplateData is passed to the entities.proto template.
type ProtoTemplateData struct {
	Layout               *ProtocolLayout
	Package              string
	GoPackage            string
	Dimensions           int
	Is3D                 bool
	ProtocolConstantSets []ProtocolConstantSetData
	Entities             []EntityData
	EntityUpdateFields   []EntityUpdateField
	EntityRemovedTag     int
	Commands             []CommandData
	ClientMessageFields  []ClientMessageField
	WorldTypes           []WorldTypeData
	WorldUpdateFields    []WorldUpdateField
	Events               []EventData
	ServerEventFields    []ServerEventField
	CustomTypes          []CustomTypeData // all project-wide custom types, for proto message generation
}

// SharedData is passed to once-per-bake shared templates (e.g. MarshalEntityRemoved,
// EntityManager, CommandRouter). Includes all entities, commands, world types, and events.
type SharedData struct {
	ProtocolImport          string
	GolemImport             string
	GoPackage               string
	Dimensions              int
	Is3D                    bool
	Collision               *CollisionData // nil when golem.yaml has no collision: section
	Content                 *ContentData   // nil unless portable definition generation is enabled
	Entities                []EntityData
	Commands                []CommandData
	WorkerCommands          []WorkerCommandData // Go server only
	WorldTypes              []WorldTypeData
	Events                  []EventData
	CustomTypes             []CustomTypeData
	WorldCatalogCustomTypes []string // deduplicated custom type names used by catalog world fields
	Fingerprint             string   // SHA-256 of all entity schemas at bake time
}

// HasMovement reports whether this protocol exposes movement callbacks.
func (sd SharedData) HasMovement() bool { return hasMovement(sd.Entities) }

// HasMovementResets reports whether generated clients need teleport IDs.
func (sd SharedData) HasMovementResets() bool {
	for _, e := range sd.Entities {
		if e.MovementReplicationRate != 0 {
			return true
		}
	}
	return false
}

func hasMovement(entities []EntityData) bool {
	for _, e := range entities {
		if e.MovementMask != 0 {
			return true
		}
	}
	return false
}

// CommandCustomTypeNames returns the sorted custom type names that command
// fields use, for templates whose command helpers name those types.
func (sd SharedData) CommandCustomTypeNames() []string {
	seen := map[string]bool{}
	var names []string
	for _, cmd := range sd.Commands {
		for _, f := range cmd.Fields {
			if f.IsCustom && !seen[f.ProtoType] {
				seen[f.ProtoType] = true
				names = append(names, f.ProtoType)
			}
		}
	}
	slices.Sort(names)
	return names
}

// WorldCatalogCustomTypeNames returns the deduplicated, sorted list of custom
// type names (e.g. "ItemType") referenced as catalog item types across all
// world types. Used by templates that need to import those names from entities_pb.
func WorldCatalogCustomTypeNames(worldTypes []WorldTypeData) []string {
	seen := map[string]bool{}
	var names []string
	for _, wt := range worldTypes {
		if wt.IsCatalog && wt.CatalogItemType != "" && !seen[wt.CatalogItemType] {
			seen[wt.CatalogItemType] = true
			names = append(names, wt.CatalogItemType)
		}
	}
	slices.Sort(names)
	return names
}

// TypeSchemaFile is the YAML model for one custom type definition (e.g. schemas/types/item.yaml).
type TypeSchemaFile struct {
	Type   string                  `yaml:"type"`
	Fields map[string]TypeFieldDef `yaml:"fields"`
}

// TypeFieldDef defines a single field in a custom type.
// Fields must use the explicit object form `{ tag: N, type: T }` — a tag is required.
type TypeFieldDef struct {
	Type string `yaml:"type"`
	Tag  int    `yaml:"tag"` // required user-slot index (1-based); proto field = Tag (no offset for custom types)
}

// CustomFieldInfo holds computed metadata for a single field in a custom type.
// A field is a scalar, a nested custom type (IsCustom; ProtoType is the type
// name) or a list of either (Collection set, IsRepeated true, ProtoType empty).
type CustomFieldInfo struct {
	Collection *CollectionInfo // list fields only
	SnakeName  string
	GoName     string
	FieldName  string
	GoType     string
	ProtoType  string
	TSType     string
	TSDefault  string
	CSType     string
	CSDefault  string
	ProtoTag   int
	IsCustom   bool            // single nested custom type
	Custom     *CustomTypeData // the nested type when IsCustom
	// List fields (IsRepeated true)
	IsRepeated    bool
	ElemProtoType string // scalar or custom type name
	ElemIsCustom  bool
}

// CustomTypeData is the fully-resolved template data for one custom type.
type CustomTypeData struct {
	Name   string
	Fields []CustomFieldInfo
}

// TSDefault returns the TypeScript object literal holding the default value
// of the type, with nested custom types expanded.
func (ct CustomTypeData) TSDefault() string {
	parts := make([]string, 0, len(ct.Fields))
	for _, cf := range ct.Fields {
		parts = append(parts, cf.FieldName+": "+cf.TSDefault)
	}
	return "{ " + strings.Join(parts, ", ") + " }"
}

// CommandSchemaFile is the YAML model for one command (e.g. schemas/commands/move.yaml).
type CommandSchemaFile struct {
	Command    string                     `yaml:"command"`
	Tag        *int                       `yaml:"tag"`         // optional ClientMessage oneof tag
	Target     string                     `yaml:"target"`      // "entity" or "session"
	EntityType string                     `yaml:"entity_type"` // required when target is "entity"
	Fields     map[string]CommandFieldDef `yaml:"fields"`
}

// CommandFieldDef defines a single field in a command schema.
// Supports scalar shorthand (`dx: float`) and explicit
// (`dx: { tag: 1, type: float }`) YAML syntax. Tag is optional for legacy
// schemas, but when one command field sets it every field in that command must.
type CommandFieldDef payloadFieldDef

// UnmarshalYAML allows scalar shorthand (`dx: float`) as well as the explicit
// object form (`dx: { type: float }`).
func (c *CommandFieldDef) UnmarshalYAML(value *yaml.Node) error {
	return unmarshalPayloadField(value, (*payloadFieldDef)(c))
}

// CommandFieldInfo holds computed metadata for a single command field.
type CommandFieldInfo PayloadFieldInfo

// CommandData is the fully-resolved template data for one command type.
type CommandData struct {
	Name       string
	UpdateTag  int // optional ClientMessage oneof tag
	LowerName  string
	Target     string // "entity" or "session"
	EntityType string // PascalCase entity name; set when Target is "entity"
	Fields     []CommandFieldInfo
}

// ClientMessageField is one oneof entry in the generated ClientMessage message.
type ClientMessageField struct {
	MessageType string
	SnakeName   string
	Tag         int
}

// LoadSchemas reads all .yaml files from the entity schemas directory and returns parsed entities.
// customTypes maps type name to resolved CustomTypeData for collection field validation.
func LoadSchemas(schemasDir string, dimensions int, customTypes map[string]CustomTypeData) ([]EntityData, error) {
	var entities []EntityData
	_, err := visitYAMLDirectory[SchemaFile](schemasDir, "schemas", false, func(filename string, sf SchemaFile) error {
		if err := validateExplicitEnvelopeTag("entity", sf.Entity, sf.Tag); err != nil {
			return fmt.Errorf("%s: %w", filename, err)
		}
		if err := validateMovementRate(sf); err != nil {
			return fmt.Errorf("%s: %w", filename, err)
		}
		entities = append(entities, BuildEntityData(sf, dimensions, customTypes))
		return nil
	})
	if err != nil {
		return nil, err
	}

	if len(entities) == 0 {
		return nil, fmt.Errorf("no entity schemas found in %s", schemasDir)
	}
	return entities, nil
}

// normalizeVarVisibility validates a var's visibility attribute.
// Empty and "all" mean public; "owner" means owner-only replication.
// Any other value is rejected.
func normalizeVarVisibility(entity, varName, visibility string) (ownerOnly bool, err error) {
	switch visibility {
	case "", "all":
		return false, nil
	case "owner":
		return true, nil
	default:
		return false, fmt.Errorf(`entity %q: var %q: visibility must be empty, "all", or "owner", got %q`, entity, varName, visibility)
	}
}

// BuildEntityData converts a parsed schema file into template-ready entity data.
// Each var must carry an explicit tag (≥ 1). Proto field numbers are offset by
// the reserved entity metadata fields: entity_id, position components, and revision.
// Dirty-bit indices below dimensions are reserved for position components.
// customTypes maps type name to resolved CustomTypeData for collection field validation.
func BuildEntityData(sf SchemaFile, dimensions int, customTypes map[string]CustomTypeData) EntityData {
	if dimensions == 0 {
		dimensions = 2
	}
	if dimensions != 2 && dimensions != 3 {
		log.Fatalf("entity %q: dimensions must be 2 or 3, got %d", sf.Entity, dimensions)
	}

	reservedNames := []string{"pos_x", "pos_y", "revision"}
	if dimensions == 3 {
		reservedNames = append(reservedNames, "pos_z")
	}
	for _, reserved := range reservedNames {
		if _, ok := sf.Vars[reserved]; ok {
			log.Fatalf("entity %q: var name %q is reserved for implicit entity metadata", sf.Entity, reserved)
		}
	}
	if err := checkReservedGeneratedNames(sf.Entity, dimensions, sf.Vars, sf.SnapshotReuse); err != nil {
		log.Fatal(err)
	}

	persistent := true
	if sf.Persistent != nil {
		persistent = *sf.Persistent
	}

	collider, err := ResolveCollider(sf.Entity, sf.Collider, dimensions)
	if err != nil {
		log.Fatal(err)
	}

	ed := EntityData{
		Name:       sf.Entity,
		UpdateTag:  optionalEnvelopeTag(sf.Tag),
		LowerName:  LcFirst(sf.Entity),
		Dimensions: dimensions,
		Is3D:       dimensions == 3,
		Global:     sf.Global,
		Persistent: persistent,
		Collider:   collider,
	}
	ed.SnapshotReuse = sf.SnapshotReuse

	usedTypes := make(map[string]CustomTypeData)
	customTypeNames := make(map[string]bool)

	keys := SortedKeys(sf.Vars)

	// Validate tags: required and unique.
	entityTagOffset := dimensions + 1 // reserves entity_id plus position fields
	seenTags := make(map[int]string, len(keys))
	for _, k := range keys {
		def := sf.Vars[k]
		if def.Tag == 0 {
			log.Fatalf("entity %q: var %q: tag is required", sf.Entity, k)
		}
		if def.Tag+entityTagOffset == 1000 {
			log.Fatalf("entity %q: var %q: tag %d maps to reserved revision proto field 1000", sf.Entity, k, def.Tag)
		}
		if prev, ok := seenTags[def.Tag]; ok {
			log.Fatalf("entity %q: vars %q and %q share tag %d", sf.Entity, prev, k, def.Tag)
		}
		seenTags[def.Tag] = k
	}

	// Process vars in tag order for stable, tag-ordered output.
	slices.SortFunc(keys, func(a, b string) int { return sf.Vars[a].Tag - sf.Vars[b].Tag })

	tickBit := dimensions // 2D: 0=posX, 1=posY; 3D additionally reserves 2=posZ

	for _, k := range keys {
		def := sf.Vars[k]
		sync := def.Sync
		if sync == "" {
			sync = "tick"
		}

		var vi VarInfo
		vi.SnakeName = k
		vi.GoName = SnakeToPascal(k)
		vi.FieldName = SnakeToCamel(k)
		vi.TSPublicName = SnakeToCamel(k)
		vi.TSPrivateName = "_" + SnakeToCamel(k)
		vi.TSProtoField = SnakeToCamel(k)
		vi.CSPublicName = SnakeToPascal(k)
		vi.CSPrivateName = "_" + SnakeToCamel(k)
		vi.CSProtoField = SnakeToPascal(k)
		vi.UserTag = def.Tag
		vi.ProtoTag = def.Tag + entityTagOffset
		vi.Sync = sync
		vi.Physics = def.Physics
		ownerOnly, visErr := normalizeVarVisibility(sf.Entity, k, def.Visibility)
		if visErr != nil {
			log.Fatal(visErr)
		}
		vi.OwnerOnly = ownerOnly

		c, collectionErr := resolveCollection(def.Type, customTypes, scalarFirst)
		if collectionErr != nil {
			if strings.HasPrefix(collectionErr.Error(), "unknown element") {
				log.Fatalf("entity %q: var %q: %s (not a scalar or custom type)", sf.Entity, k, collectionErr)
			}
			log.Fatalf("entity %q: var %q: %s", sf.Entity, k, collectionErr)
		}
		if c != nil {
			c.applyVar(&vi)
			if c.CustomType != nil {
				usedTypes[c.ElemProtoType] = *c.CustomType
			}

		} else if ct, custom := customTypes[strings.TrimSpace(def.Type)]; custom {
			name := ct.Name
			vi.IsCustom, vi.CustomType = true, &ct
			vi.GoType, vi.ProtoType, vi.TSType, vi.CSType = name, name, name, name
			vi.TSDefault, vi.CSDefault = ct.TSDefault(), "new "+name+"()"
			usedTypes[name] = ct
		} else {
			goType, ok := protoToGo[def.Type]
			if !ok {
				log.Fatalf("unknown proto type %q for var %q in entity %q", def.Type, k, sf.Entity)
			}
			tsType := protoToTS[def.Type]
			csType := protoToCS[def.Type]
			vi.GoType = goType
			vi.ProtoType = def.Type
			vi.ProtoHelper = protoToProtoHelper[def.Type]
			vi.TSType = tsType
			vi.TSDefault = tsDefaults[tsType]
			vi.CSType = csType
			vi.CSDefault = csDefaults[csType]
		}
		if _, ok := customTypes[vi.TSType]; ok {
			customTypeNames[vi.TSType] = true
		}
		if _, ok := customTypes[vi.ElemTSType]; ok {
			customTypeNames[vi.ElemTSType] = true
		}

		vi.CSPresence = vi.DeltaPresenceCS()
		ed.AllVars = append(ed.AllVars, vi)
		if sync == "tick" {
			vi.BitIndex = tickBit
			tickBit++
			ed.TickVars = append(ed.TickVars, vi)
		} else {
			ed.OnceVars = append(ed.OnceVars, vi)
		}
	}

	// Collect used custom types in sorted order for stable output.
	for _, name := range SortedKeys(usedTypes) {
		ed.UsedCustomTypes = append(ed.UsedCustomTypes, usedTypes[name])
	}
	for _, name := range SortedKeys(customTypeNames) {
		ed.CustomTypeNames = append(ed.CustomTypeNames, name)
	}

	if err := validateMovementRate(sf); err != nil {
		log.Fatal(err)
	}
	ed.MovementReplicationRate = int(sf.MovementReplicationRate)
	err = resolveMovement(&ed, sf.MovementSample)
	if err != nil {
		log.Fatal(err)
	}
	ed.Physics, err = ResolvePhysicsBindings(ed)
	if err != nil {
		log.Fatal(err)
	}
	if err := validateSnapshotReuse(ed); err != nil {
		log.Fatal(err)
	}
	layout := buildEntityWireLayout(ed, dimensions)
	ed.Wire = &layout

	return ed
}

// validateSnapshotReuse allows snapshot_reuse on persistent types. Every way
// generated code changes a var of such a type advances the state revision or
// SnapshotRecordEpoch, and no caller keeps a reference it can change in
// place: bytes, lists, dicts and custom type values are copied at every
// public boundary of an opted-in type (constructor, setters, getters,
// ApplyState, FullState, FlushDelta), while replication and capture read the
// stored values. So an unchanged revision and epoch prove unchanged state.
func validateSnapshotReuse(ed EntityData) error {
	if ed.SnapshotReuse && !ed.Persistent {
		return fmt.Errorf("entity %q: snapshot_reuse needs a persistent entity type", ed.Name)
	}
	return nil
}

// LoadCommands reads player commands from an optional directory. It rejects
// empty or duplicate names and misplaced server-only Worker commands.
func LoadCommands(commandsDir string, customTypes map[string]CustomTypeData) ([]CommandData, error) {
	type playerFile struct {
		CommandSchemaFile `yaml:",inline"`
		WorkerCommand     yaml.Node `yaml:"worker_command"`
		Reply             yaml.Node `yaml:"reply"`
	}
	var commands []CommandData
	seen := make(map[string]string) // command name -> first YAML filename
	_, err := visitYAMLDirectory[playerFile](commandsDir, "commands", true, func(filename string, file playerFile) error {
		cf := file.CommandSchemaFile
		if file.WorkerCommand.Kind != 0 || file.Reply.Kind != 0 || strings.TrimSpace(cf.Target) == "worker" {
			return fmt.Errorf("%s: Worker commands belong in worker_command_schema, not command_schema", filename)
		}
		name := strings.TrimSpace(cf.Command)
		if name == "" {
			return fmt.Errorf("%s: command schema must set a non-empty command name", filename)
		}
		if prev, ok := seen[name]; ok {
			return fmt.Errorf("duplicate command name %q in %s and %s", name, prev, filename)
		}
		if err := validateExplicitEnvelopeTag("command", name, cf.Tag); err != nil {
			return fmt.Errorf("%s: %w", filename, err)
		}
		if err := validateCommandFieldTags(cf); err != nil {
			return fmt.Errorf("%s: %w", filename, err)
		}
		seen[name] = filename
		commands = append(commands, BuildCommandData(cf, customTypes))
		return nil
	})
	if err != nil {
		return nil, err
	}
	return commands, nil
}

// BuildCommandData converts a parsed command schema file into template-ready data.
// Fields retain legacy alphabetical proto numbering when untagged. Explicitly
// tagged commands are sorted by direct proto tag instead. Entity-targeted
// commands reserve direct proto field 1 for entity_id.
// customTypes maps type name to resolved CustomTypeData so that command fields
// may reference custom composite types in addition to proto scalars.
func BuildCommandData(cf CommandSchemaFile, customTypes map[string]CustomTypeData) CommandData {
	cd := CommandData{
		Name:       cf.Command,
		UpdateTag:  optionalEnvelopeTag(cf.Tag),
		LowerName:  LcFirst(cf.Command),
		Target:     cf.Target,
		EntityType: cf.EntityType,
	}
	if cd.Target == "" {
		cd.Target = "session"
	}

	fields, err := resolvePayloadFields("command", cf.Command, cd.Target, commandFieldDefinitions(cf.Fields), customTypes)
	if err != nil {
		log.Fatal(err)
	}
	for _, field := range fields {
		cd.Fields = append(cd.Fields, CommandFieldInfo(field))
	}

	return cd
}

func commandFieldDefinitions(fields map[string]CommandFieldDef) map[string]payloadFieldDef {
	result := make(map[string]payloadFieldDef, len(fields))
	for name, field := range fields {
		result[name] = payloadFieldDef(field)
	}
	return result
}
func validateCommandFieldTags(value CommandSchemaFile) error {
	return validatePayloadFieldTags("command", value.Command, value.Target, commandFieldDefinitions(value.Fields))
}

// ValidateCommands checks entity-targeted commands reference a declared entity.
func ValidateCommands(commands []CommandData, entities []EntityData) error {
	entityNames := make(map[string]bool, len(entities))
	for _, e := range entities {
		entityNames[e.Name] = true
	}
	for _, c := range commands {
		for _, f := range c.Fields {
			if err := validPayloadFieldName("command", c.Name, PayloadFieldInfo(f)); err != nil {
				return err
			}
		}
		if c.Target != "entity" {
			continue
		}
		if c.EntityType == "" {
			return fmt.Errorf("command %q targets an entity but has no entity_type", c.Name)
		}
		if !entityNames[c.EntityType] {
			return fmt.Errorf("command %q references unknown entity_type %q", c.Name, c.EntityType)
		}
	}
	return nil
}

// EventSchemaFile is the YAML model for one server event (e.g. schemas/events/chat_message.yaml).
type EventSchemaFile struct {
	Event      string                   `yaml:"event"`
	Tag        *int                     `yaml:"tag"`         // optional ServerEvent oneof tag
	Target     string                   `yaml:"target"`      // required: "global", "session", or "entity"
	EntityType string                   `yaml:"entity_type"` // PascalCase entity name; required when target is "entity"
	FOIOnly    bool                     `yaml:"foi_only"`    // deliver only to sessions with entity in FOI; requires target "entity"
	Delivery   string                   `yaml:"delivery"`    // optional: "stream" (default), "reliable_ordered", "reliable_unordered" or "unreliable"
	Fields     map[string]EventFieldDef `yaml:"fields"`
}

// EventDeliveries maps each event delivery keyword to its runtime constant.
var EventDeliveries = map[string]string{
	"stream":             "EventStream",
	"reliable_ordered":   "EventReliableOrdered",
	"reliable_unordered": "EventReliableUnordered",
	"unreliable":         "EventUnreliable",
}

// EventFieldDef defines a single field in an event schema.
// Supports scalar shorthand (`damage: int32`) and explicit
// (`damage: { tag: 1, type: int32 }`) YAML syntax. Tag is optional for legacy
// schemas, but when one event field sets it every field in that event must.
type EventFieldDef payloadFieldDef

// UnmarshalYAML allows scalar shorthand (`damage: int32`) as well as the explicit
// object form (`damage: { type: int32 }`).
func (e *EventFieldDef) UnmarshalYAML(value *yaml.Node) error {
	return unmarshalPayloadField(value, (*payloadFieldDef)(e))
}

// EventFieldInfo holds computed metadata for a single event field.
type EventFieldInfo PayloadFieldInfo

// EventData is the fully-resolved template data for one server event type.
type EventData struct {
	Name       string
	UpdateTag  int // optional ServerEvent oneof tag
	LowerName  string
	Target     string // "global", "session", or "entity"
	EntityType string // PascalCase entity name; set when Target is "entity"
	FOIOnly    bool   // only valid when Target is "entity"
	Delivery   string // EventDeliveries key; "stream" when the schema omits it
	Fields     []EventFieldInfo
}

// DeliveryConst names the golem runtime constant for the event's delivery.
func (e EventData) DeliveryConst() string {
	if name, ok := EventDeliveries[e.Delivery]; ok {
		return name
	}
	return EventDeliveries["stream"]
}

// ServerEventField is one oneof entry in the generated ServerEvent message.
type ServerEventField struct {
	MessageType string // e.g. "ChatMessageEvent"
	SnakeName   string // e.g. "chat_message"
	Tag         int
}

// LoadEvents reads all .yaml files from the events directory and returns
// parsed events. Returns an empty slice (not an error) if the directory
// does not exist, so events are optional. Returns an error if a file has an
// empty event name or if two files declare the same event name.
func LoadEvents(eventsDir string, customTypes map[string]CustomTypeData) ([]EventData, error) {
	var events []EventData
	seen := make(map[string]string) // event name -> first YAML filename
	_, err := visitYAMLDirectory[EventSchemaFile](eventsDir, "events", true, func(filename string, ef EventSchemaFile) error {
		name := strings.TrimSpace(ef.Event)
		if name == "" {
			return fmt.Errorf("%s: event schema must set a non-empty event name", filename)
		}
		if prev, ok := seen[name]; ok {
			return fmt.Errorf("duplicate event name %q in %s and %s", name, prev, filename)
		}
		if err := validateExplicitEnvelopeTag("event", name, ef.Tag); err != nil {
			return fmt.Errorf("%s: %w", filename, err)
		}
		if err := validateEventFieldTags(ef); err != nil {
			return fmt.Errorf("%s: %w", filename, err)
		}
		seen[name] = filename
		events = append(events, BuildEventData(ef, customTypes))
		return nil
	})
	if err != nil {
		return nil, err
	}
	return events, nil
}

// BuildEventData converts a parsed event schema file into template-ready data.
// Legacy fields are sorted alphabetically and assigned proto field numbers
// starting from 1. When every field supplies an explicit tag, output is sorted
// by that direct protobuf field number. Entity-targeted events reserve field 1
// for entity_id in both modes.
func BuildEventData(ef EventSchemaFile, customTypes map[string]CustomTypeData) EventData {
	target := strings.TrimSpace(ef.Target)
	if target == "" {
		log.Fatalf("event %q: target is required (must be \"global\", \"session\", or \"entity\")", ef.Event)
	}
	ed := EventData{
		Name:       ef.Event,
		UpdateTag:  optionalEnvelopeTag(ef.Tag),
		LowerName:  LcFirst(ef.Event),
		Target:     target,
		EntityType: ef.EntityType,
		FOIOnly:    ef.FOIOnly,
		Delivery:   strings.TrimSpace(ef.Delivery),
	}
	if ed.Delivery == "" {
		ed.Delivery = "stream"
	}

	fields, err := resolvePayloadFields("event", ef.Event, ed.Target, eventFieldDefinitions(ef.Fields), customTypes)
	if err != nil {
		log.Fatal(err)
	}
	for _, field := range fields {
		ed.Fields = append(ed.Fields, EventFieldInfo(field))
	}

	return ed
}

func eventFieldDefinitions(fields map[string]EventFieldDef) map[string]payloadFieldDef {
	result := make(map[string]payloadFieldDef, len(fields))
	for name, field := range fields {
		result[name] = payloadFieldDef(field)
	}
	return result
}
func validateEventFieldTags(value EventSchemaFile) error {
	return validatePayloadFieldTags("event", value.Event, value.Target, eventFieldDefinitions(value.Fields))
}

// ValidateEvents checks event schemas for consistency: target must be a known
// value; entity_type and foi_only are only valid with target "entity"; entity_type
// is required when target is "entity" and must name a known entity.
func ValidateEvents(events []EventData, entities []EntityData) error {
	entityNames := make(map[string]bool, len(entities))
	for _, e := range entities {
		entityNames[e.Name] = true
	}
	for _, ev := range events {
		for _, f := range ev.Fields {
			if err := validPayloadFieldName("event", ev.Name, PayloadFieldInfo(f)); err != nil {
				return err
			}
		}
		switch ev.Target {
		case "global", "session", "entity":
			// valid
		default:
			return fmt.Errorf("event %q: target %q is invalid (must be \"global\", \"session\", or \"entity\")", ev.Name, ev.Target)
		}
		if _, ok := EventDeliveries[ev.Delivery]; !ok && ev.Delivery != "" {
			return fmt.Errorf("event %q: delivery %q is invalid (must be \"stream\", \"reliable_ordered\", \"reliable_unordered\", or \"unreliable\")", ev.Name, ev.Delivery)
		}
		if ev.Target != "entity" {
			if ev.EntityType != "" {
				return fmt.Errorf("event %q: entity_type requires target \"entity\", got %q", ev.Name, ev.Target)
			}
			if ev.FOIOnly {
				return fmt.Errorf("event %q: foi_only requires target \"entity\", got %q", ev.Name, ev.Target)
			}
		} else {
			if ev.EntityType == "" {
				return fmt.Errorf("event %q: entity_type is required when target is \"entity\"", ev.Name)
			}
			if !entityNames[ev.EntityType] {
				return fmt.Errorf("event %q references unknown entity_type %q", ev.Name, ev.EntityType)
			}
		}
	}
	return nil
}

// LoadWorldSchemas reads all .yaml files from the world directory and returns
// parsed world types sorted alphabetically by type name.
// WorldUpdate oneof tags are either explicit (`tag:` on every world schema) or
// auto-assigned 1..N in that sorted order when no schema sets tag.
// Returns an empty slice (not an error) if the directory does not exist, so
// world schemas are optional. Returns an error if a file has an empty world
// name or if two files declare the same world type.
func LoadWorldSchemas(worldDir string, customTypes map[string]CustomTypeData) ([]WorldTypeData, error) {
	type loadedWorld struct {
		file string
		wf   WorldSchemaFile
	}
	var loaded []loadedWorld
	seen := make(map[string]string) // world type name -> first YAML filename
	exists, err := visitYAMLDirectory[WorldSchemaFile](worldDir, "world", true, func(filename string, wf WorldSchemaFile) error {
		name := strings.TrimSpace(wf.World)
		if name == "" {
			return fmt.Errorf("%s: world schema must set a non-empty world type name", filename)
		}
		if prev, ok := seen[name]; ok {
			return fmt.Errorf("duplicate world type %q in %s and %s", name, prev, filename)
		}
		if err := validateWorldSource(filename, wf.Source); err != nil {
			return err
		}
		seen[name] = filename
		wf.World = name
		loaded = append(loaded, loadedWorld{file: filename, wf: wf})
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, nil
	}
	slices.SortFunc(loaded, func(a, b loadedWorld) int {
		return strings.Compare(a.wf.World, b.wf.World)
	})

	explicit := 0
	for _, lw := range loaded {
		if lw.wf.Tag != 0 {
			explicit++
		}
	}
	if explicit != 0 && explicit != len(loaded) {
		return nil, fmt.Errorf("world schemas: tag must be set on all world types or none (got %d/%d)", explicit, len(loaded))
	}

	seenTags := make(map[int]string)
	worldTypes := make([]WorldTypeData, 0, len(loaded))
	for i, lw := range loaded {
		wt := BuildWorldTypeData(lw.wf, customTypes)
		if explicit == 0 {
			wt.UpdateTag = i + 1
		} else {
			if lw.wf.Tag < 1 {
				return nil, fmt.Errorf("%s: world tag must be ≥ 1", lw.file)
			}
			if prev, ok := seenTags[lw.wf.Tag]; ok {
				return nil, fmt.Errorf("%s: duplicate world tag %d (also %s)", lw.file, lw.wf.Tag, prev)
			}
			seenTags[lw.wf.Tag] = lw.file
			wt.UpdateTag = lw.wf.Tag
		}
		worldTypes = append(worldTypes, wt)
	}
	if err := validateWorldManagerNames(worldTypes); err != nil {
		return nil, err
	}
	return worldTypes, nil
}

// validateWorldSource checks that a WorldSourceDef (if non-nil) has valid
// format and file fields.
func validateWorldSource(filename string, src *WorldSourceDef) error {
	if src == nil {
		return nil
	}
	if src.Format != "tiled" && src.Format != "ldtk" && src.Format != "catalog" {
		return fmt.Errorf("%s: source.format must be \"tiled\", \"ldtk\", or \"catalog\", got %q", filename, src.Format)
	}
	if strings.TrimSpace(src.File) == "" {
		return fmt.Errorf("%s: source.file must not be empty", filename)
	}
	if src.Format == "catalog" && strings.TrimSpace(src.Type) == "" {
		return fmt.Errorf("%s: catalog source must set a non-empty type", filename)
	}
	for _, ex := range src.Extract {
		if ex.Type == "bytes" {
			return fmt.Errorf("%s: source.extract %q: map properties cannot be extracted as bytes", filename, ex.Name)
		}
	}
	return nil
}

// BuildWorldTypeData converts a parsed world schema file into template-ready data.
// When the schema has a source: block, extracted properties are added as typed
// fields and a synthetic bytes tile_data field (or string map_url when url_prefix
// is set) is appended as the last field. For catalog sources, a synthetic
// collection field (list or dict of the declared custom type) is injected at tag 1.
func BuildWorldTypeData(wf WorldSchemaFile, customTypes map[string]CustomTypeData) WorldTypeData {
	dataName := wf.World + "Data"
	wt := WorldTypeData{
		Name:      wf.World,
		DataName:  dataName,
		SnakeName: ToSnakeCase(dataName),
		LowerName: LcFirst(wf.World),
		Source:    wf.Source,
	}

	// Catalog sources inject a single synthetic collection field and skip
	// the normal explicit-field processing.
	if wf.Source != nil && wf.Source.Format == "catalog" {
		wt.IsCatalog = true
		wt.CatalogKeyField = wf.Source.Key
		wt.CatalogItemType = wf.Source.Type

		catalog, err := ResolveCatalog(wf.World, wf.Source, customTypes)
		if err != nil {
			log.Fatal(err)
		}
		wt.Catalog = catalog
		fi := WorldFieldInfo{SnakeName: "items", GoName: "Items", FieldName: "items", TSProtoField: "items", CSProtoField: "Items", ProtoTag: 1}
		catalog.Collection.applyWorld(&fi)
		if catalog.Key != nil {
			wt.CatalogKeyTSType, wt.CatalogKeyCSType = catalog.Key.TSType, catalog.Key.CSType
		}

		wt.Fields = []WorldFieldInfo{fi}
		return wt
	}

	// Merge explicit fields and source-extracted fields into a single sorted set.
	type rawField struct {
		name string
		typ  string
	}
	var raw []rawField

	for k, def := range wf.Fields {
		raw = append(raw, rawField{k, def.Type})
	}
	if wf.Source != nil {
		for _, ex := range wf.Source.Extract {
			raw = append(raw, rawField{ex.Name, ex.Type})
		}
	}

	// Validate that no user field uses the reserved synthetic field name.
	syntheticName := "tile_data"
	if wf.Source != nil && wf.Source.URLPrefix != "" {
		syntheticName = "map_url"
	}
	for _, rf := range raw {
		if rf.name == syntheticName {
			log.Fatalf("world %q: field name %q is reserved when source: is set", wf.World, syntheticName)
		}
	}

	// Sort for stable proto tags.
	slices.SortFunc(raw, func(a, b rawField) int {
		return strings.Compare(a.name, b.name)
	})

	// Deduplicate: fields from wf.Fields and source.Extract may overlap only if
	// they have the same type; duplicate names with different types are fatal.
	seen := make(map[string]string)
	protoTag := 1
	for _, rf := range raw {
		if prevType, ok := seen[rf.name]; ok {
			if prevType != rf.typ {
				log.Fatalf("world %q: field %q declared twice with conflicting types %q and %q", wf.World, rf.name, prevType, rf.typ)
			}
			continue // exact duplicate — skip
		}
		seen[rf.name] = rf.typ

		c, err := resolveCollection(rf.typ, customTypes, customFirst)
		if err != nil {
			log.Fatalf("world %q: field %q: %s", wf.World, rf.name, err)
		}
		if c != nil {
			fi := WorldFieldInfo{SnakeName: rf.name, GoName: SnakeToPascal(rf.name), FieldName: SnakeToCamel(rf.name), TSProtoField: SnakeToCamel(rf.name), CSProtoField: SnakeToPascal(rf.name), ProtoTag: protoTag}
			c.applyWorld(&fi)
			protoTag++
			wt.Fields = append(wt.Fields, fi)
			continue
		}

		goType, ok := protoToGo[rf.typ]
		if !ok {
			log.Fatalf("unknown proto type %q for field %q in world %q", rf.typ, rf.name, wf.World)
		}
		tsType := protoToTS[rf.typ]
		csType := protoToCS[rf.typ]

		fi := WorldFieldInfo{
			SnakeName:    rf.name,
			GoName:       SnakeToPascal(rf.name),
			FieldName:    SnakeToCamel(rf.name),
			GoType:       goType,
			ProtoType:    rf.typ,
			TSType:       tsType,
			TSDefault:    tsDefaults[tsType],
			TSProtoField: SnakeToCamel(rf.name),
			CSType:       csType,
			CSDefault:    csDefaults[csType],
			CSProtoField: SnakeToPascal(rf.name),
			ProtoTag:     protoTag,
		}
		protoTag++
		wt.Fields = append(wt.Fields, fi)
	}

	// Append the synthetic map-data field when a tiled/ldtk source is declared.
	if wf.Source != nil {
		var synType, synGoType, synTSType, synCSType string
		if wf.Source.URLPrefix != "" {
			synType = "string"
			synGoType = protoToGo["string"]
			synTSType = protoToTS["string"]
			synCSType = protoToCS["string"]
		} else {
			synType = "bytes"
			synGoType = protoToGo["bytes"]
			synTSType = protoToTS["bytes"]
			synCSType = protoToCS["bytes"]
		}
		wt.Fields = append(wt.Fields, WorldFieldInfo{
			SnakeName:    syntheticName,
			GoName:       SnakeToPascal(syntheticName),
			FieldName:    SnakeToCamel(syntheticName),
			GoType:       synGoType,
			ProtoType:    synType,
			TSType:       synTSType,
			TSDefault:    tsDefaults[synTSType],
			TSProtoField: SnakeToCamel(syntheticName),
			CSType:       synCSType,
			CSDefault:    csDefaults[synCSType],
			CSProtoField: SnakeToPascal(syntheticName),
			ProtoTag:     protoTag,
		})
	}

	return wt
}

// ValidateCatalogFile reads the catalog YAML at path, parses it as a sequence
// of entry maps, and if keyField is non-empty, verifies that all key values are
// present, scalar and unique as decoded (so 1 and '1' differ). Returns an
// error on the first duplicate key. ValidateCatalogKeys compares keys the way
// the generated loader reads them and is what golem-bake uses.
func ValidateCatalogFile(path, keyField string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("reading catalog file: %w", err)
	}
	var entries []map[string]any
	if err := yaml.Unmarshal(data, &entries); err != nil {
		return fmt.Errorf("parsing catalog file: %w", err)
	}
	if keyField == "" {
		return nil
	}
	seen := make(map[any]int)
	for i, entry := range entries {
		val, ok := entry[keyField]
		if !ok {
			return fmt.Errorf("entry %d is missing key field %q", i, keyField)
		}
		switch val.(type) {
		case map[string]any, map[any]any, []any:
			// Not comparable as a map key; ValidateCatalogKeys also checks kinds.
			return fmt.Errorf("entry %d: key field %q must be a scalar", i, keyField)
		}
		if prev, exists := seen[val]; exists {
			return fmt.Errorf("duplicate key %v at entries %d and %d (field %q)", val, prev, i, keyField)
		}
		seen[val] = i
	}
	return nil
}

// BuildProtoData assembles the template data for entities.proto from entities,
// commands, world types, config, custom types, and events.
// It retains legacy unchecked construction; Bake uses ResolveProtoData instead.
func BuildProtoData(cfg *Config, entities []EntityData, commands []CommandData, worldTypes []WorldTypeData, customTypes []CustomTypeData, events []EventData) ProtoTemplateData {
	pd := ProtoTemplateData{
		Package:     cfg.Proto.Package,
		GoPackage:   cfg.Proto.GoPackage,
		Dimensions:  cfg.Simulation.Dimensions,
		Is3D:        cfg.Simulation.Dimensions == 3,
		Entities:    entities,
		Commands:    commands,
		CustomTypes: customTypes,
	}

	layout := allocateProtocolLayout(entities, commands, events, worldTypes)
	pd.Layout = &layout
	for _, v := range layout.Entity.Variants {
		if v.Role == "removal" {
			pd.EntityRemovedTag = v.Tag
		} else {
			pd.EntityUpdateFields = append(pd.EntityUpdateFields, EntityUpdateField{v.MessageType, v.SnakeName, v.Tag})
		}
	}
	for _, v := range layout.Command.Variants {
		pd.ClientMessageFields = append(pd.ClientMessageFields, ClientMessageField{v.MessageType, v.SnakeName, v.Tag})
	}
	for _, v := range layout.Event.Variants {
		pd.ServerEventFields = append(pd.ServerEventFields, ServerEventField{v.MessageType, v.SnakeName, v.Tag})
	}
	for _, v := range layout.World.Variants {
		pd.WorldUpdateFields = append(pd.WorldUpdateFields, WorldUpdateField{v.MessageType, v.SnakeName, v.Tag})
	}
	pd.WorldTypes, pd.Events = worldTypes, events
	return pd
}
