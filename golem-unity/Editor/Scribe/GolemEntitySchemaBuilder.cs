using System;
using System.Collections.Generic;
using System.Linq;
using System.Reflection;
using UnityEngine;

namespace GolemEngine.Unity.Editor
{
    /// <summary>One validated GolemVar field ready for entity YAML emission.</summary>
    public sealed class GolemEntityVarModel
    {
        public string SnakeName;
        public int Tag;
        public string SchemaType;
        public string SyncYaml;
        public string FieldName;
        public string Physics;
    }

    /// <summary>Validated entity schema model produced from a <see cref="GolemEntityAttribute"/> type.</summary>
    public sealed class GolemEntitySchemaModel
    {
        public string EntityName;
        public bool Global;
        public bool Persistent = true;
        public bool MovementSample;
        public string RotationKind;
        public string[] RotationFields = Array.Empty<string>();
        public string[] MovementState = Array.Empty<string>();
        public int? MovementReplicationRate;
        public string RelativePath;
        public readonly List<GolemEntityVarModel> Vars = new List<GolemEntityVarModel>();
        public readonly List<string> Errors = new List<string>();
    }

    /// <summary>Builds deterministic entity schema YAML from attributed MonoBehaviour types.</summary>
    public static class GolemEntitySchemaBuilder
    {
        private static readonly string[] Reserved2D = { "pos_x", "pos_y", "revision" };
        private static readonly string[] Reserved3D = { "pos_x", "pos_y", "pos_z", "revision" };

        /// <summary>Entity wire-tag offset: reserves entity_id plus position components.</summary>
        public static int EntityTagOffset(int dimensions)
        {
            return dimensions + 1;
        }

        /// <summary>User-slot tag that would collide with reserved revision proto field 1000.</summary>
        public static int ReservedRevisionUserTag(int dimensions)
        {
            return GolemScribeConstants.ReservedRevisionProtoField - EntityTagOffset(dimensions);
        }

        /// <summary>Builds a schema model from a component type. Does not read serialized field values.</summary>
        public static GolemEntitySchemaModel Build(Type componentType, int dimensions, string entitySchemaDir)
        {
            var model = new GolemEntitySchemaModel();
            if (componentType == null)
            {
                model.Errors.Add("Component type is required.");
                return model;
            }

            if (dimensions != 2 && dimensions != 3)
            {
                model.Errors.Add($"simulation.dimensions must be 2 or 3, got {dimensions}.");
                return model;
            }

            var entityAttr = componentType.GetCustomAttribute<GolemEntityAttribute>(inherit: false);
            if (entityAttr == null)
            {
                model.Errors.Add($"Type '{componentType.Name}' is missing [GolemEntity].");
                return model;
            }

            if (!GolemScribeNaming.IsPascalCaseIdentifier(entityAttr.Name))
            {
                model.Errors.Add(
                    $"Entity name '{entityAttr.Name}' on '{componentType.Name}' must be a PascalCase identifier.");
                return model;
            }

            model.EntityName = entityAttr.Name;
            model.Global = entityAttr.Global;
            model.Persistent = entityAttr.Persistent;
            void Bind(string kind, string[] fields, int count)
            {
                if (fields == null) return;
                if (model.RotationKind != null || fields.Length != count)
                    model.Errors.Add($"movement_sample requires one rotation binding with {count} fields for {kind}.");
                model.RotationKind = kind;
                model.RotationFields = fields;
            }
            if (entityAttr.YawDegrees != null) Bind("yaw_degrees", new[] { entityAttr.YawDegrees }, 1);
            Bind("euler_degrees", entityAttr.EulerDegrees, 3);
            Bind("quaternion", entityAttr.Quaternion, 4);
            model.MovementState = entityAttr.MovementState ?? Array.Empty<string>();
            model.MovementSample = entityAttr.MovementSample || model.RotationKind != null || entityAttr.MovementState != null;
            model.MovementReplicationRate = entityAttr.ExplicitMovementRate;
            model.RelativePath = GolemScribePaths.CombineRelative(entitySchemaDir, GolemScribeNaming.EntitySchemaFileName(model.EntityName));

            var reserved = dimensions == 3 ? Reserved3D : Reserved2D;
            var claims = new GolemScribeFieldClaims();

            foreach (var field in GolemScribeFieldInspection.Enumerate(
                         componentType, new[] { typeof(MonoBehaviour), typeof(Behaviour), typeof(Component) }, typeof(GolemVarAttribute)))
            {
                var varAttr = field.GetCustomAttribute<GolemVarAttribute>(inherit: false);
                if (varAttr == null)
                {
                    continue;
                }

                var visibility = GolemScribeFieldInspection.CheckVisibility(field);
                if (!visibility.IsSerialized)
                {
                    model.Errors.Add(
                        $"Entity '{model.EntityName}' field '{field.Name}' must be public or [SerializeField] to use [GolemVar].");
                    continue;
                }

                if (visibility.IsStatic)
                {
                    model.Errors.Add($"Entity '{model.EntityName}' field '{field.Name}' cannot be static.");
                    continue;
                }

                if (!GolemScribeTypes.TryGetSchemaType(field.FieldType, out var schemaType))
                {
                    model.Errors.Add(
                        $"Entity '{model.EntityName}' field '{field.Name}' has unsupported type '{field.FieldType}'. " +
                        "GolemVar supports int, uint, long, ulong, float, double, bool, and string only.");
                    continue;
                }

                var syncYaml = GolemScribeTypes.ToSyncYaml(varAttr.Sync);
                if (syncYaml == null)
                {
                    model.Errors.Add($"Entity '{model.EntityName}' field '{field.Name}' has invalid GolemSync value.");
                    continue;
                }

                if (varAttr.Tag < 1)
                {
                    model.Errors.Add($"Entity '{model.EntityName}' field '{field.Name}': tag is required and must be >= 1.");
                    continue;
                }

                if (varAttr.Tag + EntityTagOffset(dimensions) == GolemScribeConstants.ReservedRevisionProtoField)
                {
                    model.Errors.Add(
                        $"Entity '{model.EntityName}' field '{field.Name}': tag {varAttr.Tag} maps to reserved revision proto field 1000 " +
                        $"(dimensions={dimensions}, offset={EntityTagOffset(dimensions)}).");
                    continue;
                }

                if (claims.CheckTag(varAttr.Tag, out var previousField))
                {
                    model.Errors.Add(
                        $"Entity '{model.EntityName}': fields '{previousField}' and '{field.Name}' share tag {varAttr.Tag}.");
                    continue;
                }

                var snake = GolemScribeNaming.ToSnakeCase(field.Name);
                if (Array.IndexOf(reserved, snake) >= 0)
                {
                    model.Errors.Add(
                        $"Entity '{model.EntityName}' field '{field.Name}' maps to reserved var name '{snake}'.");
                    continue;
                }

                if (claims.CheckName(snake, out var previousName))
                {
                    model.Errors.Add(
                        $"Entity '{model.EntityName}': fields '{previousName}' and '{field.Name}' both map to '{snake}'.");
                    continue;
                }

                claims.Commit(varAttr.Tag, snake, field.Name);
                model.Vars.Add(new GolemEntityVarModel
                {
                    SnakeName = snake,
                    Tag = varAttr.Tag,
                    SchemaType = schemaType,
                    SyncYaml = syncYaml,
                    FieldName = field.Name,
                    Physics = varAttr.Physics
                });
            }

            model.Vars.Sort((a, b) => a.Tag.CompareTo(b.Tag));
            ValidateMovement(model, dimensions);
            GolemPhysicsBindingValidation.Validate(model, dimensions);
            return model;
        }

        internal static void ValidateMovement(GolemEntitySchemaModel model, int dimensions)
        {
            if (model.MovementReplicationRate.HasValue &&
                (model.MovementReplicationRate.Value <= 0 || !model.MovementSample))
                model.Errors.Add("movement_replication_rate requires movement_sample and a positive rate.");

            if (model.MovementSample)
            {
                var seen = new HashSet<string>(StringComparer.Ordinal);
                foreach (var name in model.RotationFields)
                    if (!seen.Add(name) || !model.Vars.Any(v => v.SnakeName == name && v.SyncYaml == "tick" &&
                        (v.SchemaType == "float" || v.SchemaType == "double")))
                        model.Errors.Add($"movement_sample rotation '{name}' must name a unique float or double tick field.");
                foreach (var name in model.MovementState)
                    if (!seen.Add(name) || !model.Vars.Any(v => v.SnakeName == name && v.SyncYaml == "tick"))
                        model.Errors.Add($"movement_sample '{name}' must name a unique tick field.");
                if (dimensions + model.Vars.Count(v => v.SyncYaml == "tick") > 64)
                    model.Errors.Add("movement_sample requires a 64-bit delta mask.");
            }
        }

        /// <summary>Emits deterministic entity schema YAML for a validated model.</summary>
        public static string BuildYaml(GolemEntitySchemaModel model)
        {
            if (model == null)
            {
                throw new ArgumentNullException(nameof(model));
            }

            var lines = new List<string>
            {
                "entity: " + GolemYamlWriter.FormatScalar(model.EntityName)
            };

            if (model.Global)
            {
                lines.Add("global: true");
            }

            if (!model.Persistent)
            {
                lines.Add("persistent: false");
            }

            if (model.MovementSample)
            {
                lines.Add(model.RotationKind == null && model.MovementState.Length == 0 ? "movement_sample: {}" : "movement_sample:");
                if (model.RotationKind != null)
                {
                    lines.Add("  rotation:");
                    var fields = string.Join(", ", model.RotationFields.Select(name => GolemYamlWriter.FormatScalar(name)));
                    lines.Add("    " + model.RotationKind + ": " + (model.RotationKind == "yaw_degrees" ? fields : "[" + fields + "]"));
                }
                if (model.MovementState.Length != 0)
                {
                    lines.Add("  state:");
                    foreach (var name in model.MovementState)
                        lines.Add("    - " + GolemYamlWriter.FormatScalar(name));
                }
            }

            if (model.MovementReplicationRate.HasValue)
                lines.Add("movement_replication_rate: " + model.MovementReplicationRate.Value);

            lines.Add("vars:");
            if (model.Vars.Count == 0)
            {
                lines.Add("  {}");
            }
            else
            {
                foreach (var variable in model.Vars.OrderBy(v => v.Tag))
                {
                    lines.Add("  " + variable.SnakeName + ":");
                    lines.Add("    tag: " + GolemYamlWriter.FormatInt(variable.Tag));
                    lines.Add("    type: " + GolemYamlWriter.FormatScalar(variable.SchemaType));
                    lines.Add("    sync: " + GolemYamlWriter.FormatScalar(variable.SyncYaml));
                    if (!string.IsNullOrEmpty(variable.Physics))
                        lines.Add("    physics: " + GolemYamlWriter.FormatScalar(variable.Physics));
                }
            }

            return GolemYamlWriter.BuildDocument(lines);
        }
    }
}
