package handlers

import (
	"fmt"
	"net/http"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"github.com/nlstn/go-odata/internal/metadata"
	"github.com/nlstn/go-odata/internal/version"
)

// handleMetadataXML handles XML metadata format with version-specific caching
func (h *MetadataHandler) handleMetadataXML(w http.ResponseWriter, r *http.Request) {
	// Get the negotiated OData version from the request context
	ver := version.GetVersion(r.Context())
	versionKey := ver.String()

	// Lock-free cache lookup (fast path - common case)
	if cached, ok := h.cachedXML.Load(versionKey); ok {
		cachedBytes, ok := cached.([]byte)
		if !ok {
			// Cache corruption - rebuild
			h.cachedXML.Delete(versionKey)
			h.cacheSizeXML.Add(-1)
			h.logger.Warn("Invalid cache entry, rebuilding", "version", versionKey)
		} else {

			if r.Method == http.MethodHead {
				w.Header().Set("Content-Length", fmt.Sprintf("%d", len(cachedBytes)))
				w.WriteHeader(http.StatusOK)
				return
			}

			w.WriteHeader(http.StatusOK)
			if _, err := w.Write(cachedBytes); err != nil {
				h.logger.Error("Error writing metadata response", "error", err)
			}
			return
		}
	}

	// Cache miss - build metadata (slow path)
	model := h.newMetadataModel()
	cached := []byte(h.buildMetadataDocument(model, ver))

	// Store in cache using LoadOrStore for thread safety
	// (another goroutine might have built it while we were building)
	actual, loaded := h.cachedXML.LoadOrStore(versionKey, cached)
	if !loaded {
		// We stored our version, increment counter and check for eviction
		newSize := h.cacheSizeXML.Add(1)
		if newSize > maxCacheEntries {
			h.evictOldCacheEntriesXML()
		}
	}

	// Use the actual cached value (ours or the one that was stored by another goroutine)
	cachedBytes, ok := actual.([]byte)
	if !ok {
		// Should never happen, but handle gracefully
		h.logger.Error("Invalid cache entry type", "version", versionKey)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	if r.Method == http.MethodHead {
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(cachedBytes)))
		w.WriteHeader(http.StatusOK)
		return
	}

	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(cachedBytes); err != nil {
		h.logger.Error("Error writing metadata response", "error", err)
	}
}

func (h *MetadataHandler) buildMetadataDocument(model metadataModel, ver version.Version) string {
	var builder strings.Builder

	// Collect all vocabulary namespaces used in annotations
	usedVocabularies := model.collectUsedVocabularies()
	vocabularyAliases := metadata.VocabularyAliasMap()

	fmt.Fprintf(&builder, `<?xml version="1.0" encoding="UTF-8"?>
<edmx:Edmx xmlns:edmx="http://docs.oasis-open.org/odata/ns/edmx" Version="%s">
`, ver.String())

	// Add Reference elements for used vocabularies
	for _, ns := range usedVocabularies {
		alias := vocabularyAliases[ns]
		if alias == "" {
			// Use the last part of namespace as alias if not in map
			parts := strings.Split(ns, ".")
			alias = parts[len(parts)-1]
		}
		uri := vocabularyURI(ns)
		fmt.Fprintf(&builder, `  <edmx:Reference Uri="%s">
    <edmx:Include Namespace="%s" Alias="%s" />
  </edmx:Reference>
`, uri, ns, alias)
	}

	fmt.Fprintf(&builder, `  <edmx:DataServices>
    <Schema xmlns="http://docs.oasis-open.org/odata/ns/edm" Namespace="%s">
`, model.namespace)

	builder.WriteString(h.buildEnumTypes(model))
	builder.WriteString(h.buildTypeDefinitions(model))
	builder.WriteString(h.buildComplexTypes(model))
	builder.WriteString(h.buildEntityTypes(model))
	builder.WriteString(h.buildFunctionTypes(model))
	builder.WriteString(h.buildActionTypes(model))
	builder.WriteString(h.buildEntityContainer(model))
	builder.WriteString(h.buildAnnotations(model))

	builder.WriteString(`    </Schema>
  </edmx:DataServices>
</edmx:Edmx>`)

	return builder.String()
}

func (h *MetadataHandler) getEdmTypeName(t reflect.Type) string {
	if t == nil {
		return "Edm.String"
	}

	// Handle pointer types
	if t.Kind() == reflect.Ptr {
		return h.getEdmTypeName(t.Elem())
	}

	// interface{} / any → Edm.Untyped
	if t.Kind() == reflect.Interface {
		return "Edm.Untyped"
	}

	// json.RawMessage → Edm.Untyped (must be checked before the slice/array branch)
	if t == metadata.JSONRawMessageType {
		return "Edm.Untyped"
	}

	// Handle slice/array types (Collection)
	if t.Kind() == reflect.Slice || t.Kind() == reflect.Array {
		elemType := h.getEdmTypeName(t.Elem())
		return fmt.Sprintf("Collection(%s)", elemType)
	}

	// Handle basic types
	switch t.Kind() {
	case reflect.String:
		return "Edm.String"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32:
		return "Edm.Int32"
	case reflect.Int64:
		return "Edm.Int64"
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32:
		return "Edm.Int32"
	case reflect.Uint64:
		return "Edm.Int64"
	case reflect.Float32:
		return "Edm.Single"
	case reflect.Float64:
		return "Edm.Double"
	case reflect.Bool:
		return "Edm.Boolean"
	case reflect.Struct:
		// Check for time.Time
		if t.String() == "time.Time" {
			return "Edm.DateTimeOffset"
		}
		return fmt.Sprintf("%s.%s", h.namespaceOrDefault(), t.Name())
	default:
		return "Edm.String"
	}
}

func (h *MetadataHandler) buildEnumTypes(model metadataModel) string {
	enumDefinitions := h.sortedEnumDefinitions(model)
	if len(enumDefinitions) == 0 {
		return ""
	}

	var builder strings.Builder
	for _, definition := range enumDefinitions {
		builder.WriteString(h.buildEnumType(definition.name, definition.info))
	}

	return builder.String()
}

func (h *MetadataHandler) buildEnumType(enumTypeName string, info *enumTypeInfo) string {
	if info == nil {
		return ""
	}

	flagsAttr := ""
	if info.IsFlags {
		flagsAttr = ` IsFlags="true"`
	}

	underlyingType := "Edm.Int32"
	if info.UnderlyingType != "" {
		underlyingType = info.UnderlyingType
	}

	var builder strings.Builder
	builder.WriteString(fmt.Sprintf(`      <EnumType Name="%s" UnderlyingType="%s"%s>`, enumTypeName, underlyingType, flagsAttr))
	builder.WriteString("\n")

	for _, member := range info.Members {
		builder.WriteString(fmt.Sprintf(`        <Member Name="%s" Value="%d" />`, member.Name, member.Value))
		builder.WriteString("\n")
	}

	builder.WriteString("      </EnumType>\n")
	return builder.String()
}

func (h *MetadataHandler) buildTypeDefinitions(model metadataModel) string {
	typeDefinitions := h.sortedTypeDefinitions(model)
	if len(typeDefinitions) == 0 {
		return ""
	}

	var builder strings.Builder
	for _, definition := range typeDefinitions {
		builder.WriteString(h.buildTypeDefinition(definition.name, definition.info))
	}

	return builder.String()
}

func (h *MetadataHandler) buildTypeDefinition(name string, info *typeDefinitionInfo) string {
	if info == nil {
		return ""
	}

	underlyingType := info.UnderlyingType
	if underlyingType == "" {
		underlyingType = "Edm.String"
	}

	var facets strings.Builder
	if info.MaxLength > 0 && (underlyingType == "Edm.String" || underlyingType == "Edm.Binary") {
		facets.WriteString(fmt.Sprintf(` MaxLength="%d"`, info.MaxLength))
	}
	if underlyingType == "Edm.Decimal" {
		if info.Precision > 0 {
			facets.WriteString(fmt.Sprintf(` Precision="%d"`, info.Precision))
		}
		if info.Scale > 0 {
			facets.WriteString(fmt.Sprintf(` Scale="%d"`, info.Scale))
		}
	}

	return fmt.Sprintf("      <TypeDefinition Name=%q UnderlyingType=%q%s />\n", name, underlyingType, facets.String())
}

func (h *MetadataHandler) buildComplexTypes(model metadataModel) string {
	complexTypes := model.collectComplexTypes()
	if len(complexTypes) == 0 {
		return ""
	}

	names := make([]string, 0, len(complexTypes))
	for name := range complexTypes {
		names = append(names, name)
	}
	sort.Strings(names)

	var builder strings.Builder
	for _, name := range names {
		builder.WriteString(h.buildComplexType(model, complexTypes[name]))
	}
	return builder.String()
}

func (h *MetadataHandler) buildComplexType(model metadataModel, info *complexTypeInfo) string {
	var builder strings.Builder
	builder.WriteString(fmt.Sprintf("      <ComplexType Name=%q>\n", info.TypeName))

	for _, prop := range info.Fields {
		if prop.IsNavigationProp {
			continue
		}

		edmType := h.propertyEdmType(model, prop)
		nullableValue, _ := h.propertyNullable(prop)
		nullable := "false"
		if nullableValue {
			nullable = "true"
		}

		typeName := edmType
		if prop.IsStringCollection {
			typeName = "Collection(" + edmType + ")"
		}
		attrs := fmt.Sprintf(`Name="%s" Type="%s" Nullable="%s"`, prop.JsonName, typeName, nullable)

		if prop.MaxLength > 0 && (edmType == "Edm.String" || edmType == "Edm.Binary") {
			attrs += fmt.Sprintf(` MaxLength="%d"`, prop.MaxLength)
		}
		if edmType == "Edm.Decimal" {
			if prop.Precision > 0 {
				attrs += fmt.Sprintf(` Precision="%d"`, prop.Precision)
			}
			if prop.Scale > 0 {
				attrs += fmt.Sprintf(` Scale="%d"`, prop.Scale)
			}
		}
		if prop.DefaultValue != "" {
			attrs += fmt.Sprintf(` DefaultValue="%s"`, prop.DefaultValue)
		}

		builder.WriteString(fmt.Sprintf("        <Property %s />\n", attrs))
	}

	for _, prop := range info.Fields {
		if !prop.IsNavigationProp {
			continue
		}

		navTypeName := model.qualifiedTypeName(prop.NavigationTarget)
		if prop.NavigationIsArray {
			navTypeName = fmt.Sprintf("Collection(%s)", navTypeName)
		}

		containsTargetAttr := ""
		if prop.NavigationContainsTarget {
			containsTargetAttr = ` ContainsTarget="true"`
		}

		builder.WriteString(fmt.Sprintf("        <NavigationProperty Name=%q Type=%q%s />\n",
			prop.JsonName, navTypeName, containsTargetAttr))
	}

	builder.WriteString("      </ComplexType>\n")
	return builder.String()
}

func (h *MetadataHandler) buildEntityTypes(model metadataModel) string {
	var builder strings.Builder
	for _, entityMeta := range model.entities {
		builder.WriteString(h.buildEntityType(model, entityMeta))
	}
	return builder.String()
}

func (h *MetadataHandler) buildFunctionTypes(model metadataModel) string {
	if len(model.functions) == 0 {
		return ""
	}

	var builder strings.Builder

	// Group functions by name (for overload signatures)
	for funcName, funcDefs := range model.functions {
		for _, funcDef := range funcDefs {
			builder.WriteString(fmt.Sprintf(`      <Function Name="%s" IsBound="%v">`+"\n", funcName, funcDef.IsBound))

			if funcDef.IsBound {
				bindingType := h.operationBindingType(model, funcDef.EntitySet)
				builder.WriteString(fmt.Sprintf(`        <Parameter Name="bindingParameter" Type="%s" Nullable="false" />`+"\n", bindingType))
			}

			// Add parameters
			if len(funcDef.Parameters) > 0 {
				for _, param := range funcDef.Parameters {
					paramType := h.getEdmTypeName(param.Type)
					nullable := "false"
					if !param.Required {
						nullable = "true"
					}
					builder.WriteString(fmt.Sprintf(`        <Parameter Name="%s" Type="%s" Nullable="%s" />
`, param.Name, paramType, nullable))
				}
			}

			if funcDef.ReturnType != nil {
				returnType := h.getEdmTypeName(funcDef.ReturnType)
				builder.WriteString(fmt.Sprintf(`        <ReturnType Type="%s" />`+"\n", returnType))
			}

			builder.WriteString(`      </Function>` + "\n")
		}
	}

	return builder.String()
}

func (h *MetadataHandler) buildActionTypes(model metadataModel) string {
	if len(model.actions) == 0 {
		return ""
	}

	var builder strings.Builder

	// Group actions by name (for overload signatures)
	for actionName, actionDefs := range model.actions {
		for _, actionDef := range actionDefs {
			builder.WriteString(fmt.Sprintf(`      <Action Name="%s" IsBound="%v">`+"\n", actionName, actionDef.IsBound))

			if actionDef.IsBound {
				bindingType := h.operationBindingType(model, actionDef.EntitySet)
				builder.WriteString(fmt.Sprintf(`        <Parameter Name="bindingParameter" Type="%s" Nullable="false" />`+"\n", bindingType))
			}

			// Add parameters
			if len(actionDef.Parameters) > 0 {
				for _, param := range actionDef.Parameters {
					paramType := h.getEdmTypeName(param.Type)
					nullable := "false"
					if !param.Required {
						nullable = "true"
					}
					builder.WriteString(fmt.Sprintf(`        <Parameter Name="%s" Type="%s" Nullable="%s" />
`, param.Name, paramType, nullable))
				}
			}

			if actionDef.ReturnType != nil {
				returnType := h.getEdmTypeName(actionDef.ReturnType)
				builder.WriteString(fmt.Sprintf(`        <ReturnType Type="%s" />`+"\n", returnType))
			}

			builder.WriteString(`      </Action>` + "\n")
		}
	}

	return builder.String()
}

func (h *MetadataHandler) buildEntityType(model metadataModel, entityMeta *metadata.EntityMetadata) string {
	hasStreamAttr := ""
	if entityMeta.HasStream {
		hasStreamAttr = ` HasStream="true"`
	}

	openTypeAttr := ""
	if entityMeta.IsOpenType {
		openTypeAttr = ` OpenType="true"`
	}

	abstractAttr := ""
	if entityMeta.IsAbstract {
		abstractAttr = ` Abstract="true"`
	}

	baseTypeAttr := ""
	if entityMeta.BaseType != "" {
		baseTypeAttr = fmt.Sprintf(` BaseType="%s"`, entityMeta.BaseType)
	}

	var builder strings.Builder
	builder.WriteString(fmt.Sprintf(`      <EntityType Name="%s"%s%s%s%s>
`, entityMeta.EntityName, hasStreamAttr, openTypeAttr, abstractAttr, baseTypeAttr))

	// Derived types (BaseType set) inherit their key from the base type; omit the Key element.
	if entityMeta.BaseType == "" {
		builder.WriteString(`        <Key>
`)
		for _, keyProp := range entityMeta.KeyProperties {
			builder.WriteString(fmt.Sprintf(`          <PropertyRef Name="%s" />
`, keyProp.JsonName))
		}
		builder.WriteString(`        </Key>
`)
	}

	builder.WriteString(h.buildRegularProperties(model, entityMeta))
	builder.WriteString(h.buildNavigationProperties(model, entityMeta))

	builder.WriteString(`      </EntityType>
`)
	return builder.String()
}

func (h *MetadataHandler) buildRegularProperties(model metadataModel, entityMeta *metadata.EntityMetadata) string {
	var builder strings.Builder
	for _, prop := range entityMeta.Properties {
		if prop.IsNavigationProp || prop.IsStream {
			continue
		}

		if strings.HasSuffix(prop.FieldName, "ContentType") || strings.HasSuffix(prop.FieldName, "Content") {
			isStreamField := false
			for _, streamProp := range entityMeta.StreamProperties {
				if prop.FieldName == streamProp.StreamContentTypeField || prop.FieldName == streamProp.StreamContentField {
					isStreamField = true
					break
				}
			}
			if isStreamField {
				continue
			}
		}

		edmType := h.propertyEdmType(model, &prop)
		nullableValue, _ := h.propertyNullable(&prop)
		nullable := "false"
		if nullableValue {
			nullable = "true"
		}

		typeName := edmType
		if prop.IsStringCollection {
			typeName = "Collection(" + edmType + ")"
		}
		attrs := fmt.Sprintf(`Name="%s" Type="%s" Nullable="%s"`, prop.JsonName, typeName, nullable)

		// MaxLength is valid for Edm.String and Edm.Binary
		if prop.MaxLength > 0 && (edmType == "Edm.String" || edmType == "Edm.Binary") {
			attrs += fmt.Sprintf(` MaxLength="%d"`, prop.MaxLength)
		}
		// Precision and Scale are ONLY valid for Edm.Decimal per OData CSDL spec
		if edmType == "Edm.Decimal" {
			if prop.Precision > 0 {
				attrs += fmt.Sprintf(` Precision="%d"`, prop.Precision)
			}
			if prop.Scale > 0 {
				attrs += fmt.Sprintf(` Scale="%d"`, prop.Scale)
			}
		}
		if prop.DefaultValue != "" {
			attrs += fmt.Sprintf(` DefaultValue="%s"`, prop.DefaultValue)
		}

		builder.WriteString(fmt.Sprintf(`        <Property %s />
`, attrs))
	}

	for _, streamProp := range entityMeta.StreamProperties {
		builder.WriteString(fmt.Sprintf(`        <Property Name="%s" Type="Edm.Stream" />
`, streamProp.Name))
	}

	return builder.String()
}

func (h *MetadataHandler) buildNavigationProperties(model metadataModel, entityMeta *metadata.EntityMetadata) string {
	var builder strings.Builder
	for _, prop := range entityMeta.Properties {
		if !prop.IsNavigationProp {
			continue
		}

		typeName := model.qualifiedTypeName(prop.NavigationTarget)
		if prop.NavigationIsArray {
			typeName = fmt.Sprintf("Collection(%s)", typeName)
		}

		containsTargetAttr := ""
		if prop.NavigationContainsTarget {
			containsTargetAttr = ` ContainsTarget="true"`
		}

		if constraints := model.csdlReferentialConstraints(entityMeta, &prop); len(constraints) > 0 {
			builder.WriteString(fmt.Sprintf(`        <NavigationProperty Name="%s" Type="%s"%s>
`, prop.JsonName, typeName, containsTargetAttr))
			dependents := make([]string, 0, len(constraints))
			for dependent := range constraints {
				dependents = append(dependents, dependent)
			}
			sort.Strings(dependents)
			for _, dependent := range dependents {
				builder.WriteString(fmt.Sprintf(`          <ReferentialConstraint Property="%s" ReferencedProperty="%s" />
`, dependent, constraints[dependent]))
			}
			builder.WriteString(`        </NavigationProperty>
`)
		} else {
			builder.WriteString(fmt.Sprintf(`        <NavigationProperty Name="%s" Type="%s"%s />
`, prop.JsonName, typeName, containsTargetAttr))
		}
	}
	return builder.String()
}

func (h *MetadataHandler) buildEntityContainer(model metadataModel) string {
	var builder strings.Builder
	builder.WriteString(`      <EntityContainer Name="Container">
`)
	fmt.Fprintf(&builder, `        <Annotation Term="%s"><Collection>`, odataVersionsTerm)
	for _, supported := range version.SupportedVersions() {
		fmt.Fprintf(&builder, "<String>%s</String>", supported)
	}
	builder.WriteString("</Collection></Annotation>\n")
	for entitySetName, entityMeta := range model.entities {
		// Skip entities that are only accessible via navigation properties (no top-level EntitySet entry)
		if entityMeta.IsAccessibleOnlyViaNavigation {
			continue
		}
		navigationBindings := h.navigationBindings(model, entityMeta)
		if entityMeta.IsSingleton {
			builder.WriteString(fmt.Sprintf(`        <Singleton Name="%s" Type="%s">
`, entityMeta.SingletonName, model.qualifiedTypeName(entityMeta.EntityName)))
			for _, binding := range navigationBindings {
				builder.WriteString(fmt.Sprintf(`          <NavigationPropertyBinding Path="%s" Target="%s" />
`, binding.path, binding.target))
			}
			builder.WriteString(`        </Singleton>
`)
		} else {
			builder.WriteString(fmt.Sprintf(`        <EntitySet Name="%s" EntityType="%s">
`, entitySetName, model.qualifiedTypeName(entityMeta.EntityName)))
			for _, binding := range navigationBindings {
				builder.WriteString(fmt.Sprintf(`          <NavigationPropertyBinding Path="%s" Target="%s" />
`, binding.path, binding.target))
			}
			builder.WriteString(`        </EntitySet>
`)
		}
	}

	// Add FunctionImport elements for unbound functions
	seenFunctionImports := make(map[string]struct{})
	for funcName, funcDefs := range model.functions {
		for _, funcDef := range funcDefs {
			if funcDef.IsBound {
				continue
			}
			if _, exists := seenFunctionImports[funcName]; exists {
				continue
			}
			seenFunctionImports[funcName] = struct{}{}
			builder.WriteString(fmt.Sprintf(`        <FunctionImport Name="%s" Function="%s.%s" />`+"\n", funcName, model.namespace, funcName))
		}
	}

	// Add ActionImport elements for unbound actions
	seenActionImports := make(map[string]struct{})
	for actionName, actionDefs := range model.actions {
		for _, actionDef := range actionDefs {
			if actionDef.IsBound {
				continue
			}
			if _, exists := seenActionImports[actionName]; exists {
				continue
			}
			seenActionImports[actionName] = struct{}{}
			builder.WriteString(fmt.Sprintf(`        <ActionImport Name="%s" Action="%s.%s" />`+"\n", actionName, model.namespace, actionName))
		}
	}

	builder.WriteString(`      </EntityContainer>
`)
	return builder.String()
}

func (h *MetadataHandler) operationBindingType(model metadataModel, entitySetName string) string {
	entityMeta, ok := model.entities[entitySetName]
	if !ok || entityMeta == nil {
		return "Edm.String"
	}
	return model.qualifiedTypeName(entityMeta.EntityName)
}

// buildAnnotations builds the Annotations sections for all annotated targets
func (h *MetadataHandler) buildAnnotations(model metadataModel) string {
	var builder strings.Builder

	// Advertise schema versioning via Core.SchemaVersion annotation on the Schema namespace.
	// This annotation signals to clients that $schemaversion is supported (OData 4.01, §11.2.12).
	if model.schemaVersion != "" {
		builder.WriteString(fmt.Sprintf(`      <Annotations Target="%s">
        <Annotation Term="Core.SchemaVersion" String="%s" />
      </Annotations>
`, model.namespace, escapeXML(model.schemaVersion)))
	}

	if model.containerAnnotations != nil && model.containerAnnotations.Len() > 0 {
		target := fmt.Sprintf("%s.Container", model.namespace)
		builder.WriteString(fmt.Sprintf(`      <Annotations Target="%s">
`, target))
		for _, annotation := range model.containerAnnotations.Get() {
			if annotation.QualifiedTerm() == odataVersionsTerm {
				continue
			}
			builder.WriteString(h.buildAnnotationXML(annotation))
		}
		builder.WriteString(`      </Annotations>
`)
	}

	// Build annotations for each entity type and its properties
	for _, entityMeta := range model.entities {
		if entityMeta.IsSingleton {
			if entityMeta.SingletonAnnotations != nil && entityMeta.SingletonAnnotations.Len() > 0 {
				target := fmt.Sprintf("%s.Container/%s", model.namespace, entityMeta.SingletonName)
				builder.WriteString(fmt.Sprintf(`      <Annotations Target="%s">
`, target))
				for _, annotation := range entityMeta.SingletonAnnotations.Get() {
					builder.WriteString(h.buildAnnotationXML(annotation))
				}
				builder.WriteString(`      </Annotations>
`)
			}
		} else if entityMeta.EntitySetAnnotations != nil && entityMeta.EntitySetAnnotations.Len() > 0 {
			target := fmt.Sprintf("%s.Container/%s", model.namespace, entityMeta.EntitySetName)
			builder.WriteString(fmt.Sprintf(`      <Annotations Target="%s">
`, target))
			for _, annotation := range entityMeta.EntitySetAnnotations.Get() {
				builder.WriteString(h.buildAnnotationXML(annotation))
			}
			builder.WriteString(`      </Annotations>
`)
		}

		// Entity type annotations
		if entityMeta.Annotations != nil && entityMeta.Annotations.Len() > 0 {
			target := model.qualifiedTypeName(entityMeta.EntityName)
			builder.WriteString(fmt.Sprintf(`      <Annotations Target="%s">
`, target))
			for _, annotation := range entityMeta.Annotations.Get() {
				builder.WriteString(h.buildAnnotationXML(annotation))
			}
			builder.WriteString(`      </Annotations>
`)
		}

		// Property annotations
		for _, prop := range entityMeta.Properties {
			if prop.Annotations != nil && prop.Annotations.Len() > 0 {
				target := fmt.Sprintf("%s/%s", model.qualifiedTypeName(entityMeta.EntityName), prop.JsonName)
				builder.WriteString(fmt.Sprintf(`      <Annotations Target="%s">
`, target))
				for _, annotation := range prop.Annotations.Get() {
					builder.WriteString(h.buildAnnotationXML(annotation))
				}
				builder.WriteString(`      </Annotations>
`)
			}
		}
	}

	return builder.String()
}

// buildAnnotationXML builds the XML representation of a single annotation
func (h *MetadataHandler) buildAnnotationXML(annotation metadata.Annotation) string {
	indentStr := strings.Repeat(" ", 8)

	escapedTerm := escapeXML(annotation.Term)
	qualifierAttr := ""
	if annotation.Qualifier != "" {
		qualifierAttr = fmt.Sprintf(` Qualifier="%s"`, escapeXML(annotation.Qualifier))
	}

	if collectionValues, ok := annotationCollectionValues(annotation.Value); ok {
		var builder strings.Builder
		builder.WriteString(fmt.Sprintf(`%s<Annotation Term="%s"%s>
`, indentStr, escapedTerm, qualifierAttr))
		builder.WriteString(h.buildAnnotationCollectionXML(collectionValues, 10))
		builder.WriteString(fmt.Sprintf(`%s</Annotation>
`, indentStr))
		return builder.String()
	}

	if recordValues, ok := annotationRecordValues(annotation.Value); ok {
		var builder strings.Builder
		builder.WriteString(fmt.Sprintf(`%s<Annotation Term="%s"%s>
`, indentStr, escapedTerm, qualifierAttr))
		builder.WriteString(h.buildAnnotationRecordXML(recordValues, 10))
		builder.WriteString(fmt.Sprintf(`%s</Annotation>
`, indentStr))
		return builder.String()
	}

	// Handle boolean values inline
	if boolVal, ok := annotation.Value.(bool); ok {
		return fmt.Sprintf(`%s<Annotation Term="%s"%s Bool="%t" />
`, indentStr, escapedTerm, qualifierAttr, boolVal)
	}

	// Handle string values
	if strVal, ok := annotation.Value.(string); ok {
		return fmt.Sprintf(`%s<Annotation Term="%s"%s String="%s" />
`, indentStr, escapedTerm, qualifierAttr, escapeXML(strVal))
	}

	// Handle integer values (all signed integer types)
	switch intVal := annotation.Value.(type) {
	case int:
		return fmt.Sprintf(`%s<Annotation Term="%s"%s Int="%d" />
`, indentStr, escapedTerm, qualifierAttr, intVal)
	case int8:
		return fmt.Sprintf(`%s<Annotation Term="%s"%s Int="%d" />
`, indentStr, escapedTerm, qualifierAttr, intVal)
	case int16:
		return fmt.Sprintf(`%s<Annotation Term="%s"%s Int="%d" />
`, indentStr, escapedTerm, qualifierAttr, intVal)
	case int32:
		return fmt.Sprintf(`%s<Annotation Term="%s"%s Int="%d" />
`, indentStr, escapedTerm, qualifierAttr, intVal)
	case int64:
		return fmt.Sprintf(`%s<Annotation Term="%s"%s Int="%d" />
`, indentStr, escapedTerm, qualifierAttr, intVal)
	case uint:
		return fmt.Sprintf(`%s<Annotation Term="%s"%s Int="%d" />
`, indentStr, escapedTerm, qualifierAttr, intVal)
	case uint8:
		return fmt.Sprintf(`%s<Annotation Term="%s"%s Int="%d" />
`, indentStr, escapedTerm, qualifierAttr, intVal)
	case uint16:
		return fmt.Sprintf(`%s<Annotation Term="%s"%s Int="%d" />
`, indentStr, escapedTerm, qualifierAttr, intVal)
	case uint32:
		return fmt.Sprintf(`%s<Annotation Term="%s"%s Int="%d" />
`, indentStr, escapedTerm, qualifierAttr, intVal)
	case uint64:
		return fmt.Sprintf(`%s<Annotation Term="%s"%s Int="%d" />
`, indentStr, escapedTerm, qualifierAttr, intVal)
	}

	// Handle float values (both float32 and float64)
	if floatVal, ok := annotation.Value.(float64); ok {
		return fmt.Sprintf(`%s<Annotation Term="%s"%s Float="%g" />
`, indentStr, escapedTerm, qualifierAttr, floatVal)
	}
	if floatVal, ok := annotation.Value.(float32); ok {
		return fmt.Sprintf(`%s<Annotation Term="%s"%s Float="%g" />
`, indentStr, escapedTerm, qualifierAttr, float64(floatVal))
	}

	// Default: treat as string with XML escaping
	escapedValue := escapeXML(fmt.Sprintf("%v", annotation.Value))
	return fmt.Sprintf(`%s<Annotation Term="%s"%s String="%s" />
`, indentStr, escapedTerm, qualifierAttr, escapedValue)
}

func (h *MetadataHandler) buildAnnotationCollectionXML(values []interface{}, indent int) string {
	indentStr := strings.Repeat(" ", indent)
	childIndent := indent + 2

	var builder strings.Builder
	builder.WriteString(fmt.Sprintf(`%s<Collection>
`, indentStr))
	for _, value := range values {
		builder.WriteString(h.buildAnnotationValueElementXML(value, childIndent))
	}
	builder.WriteString(fmt.Sprintf(`%s</Collection>
`, indentStr))
	return builder.String()
}

func (h *MetadataHandler) buildAnnotationRecordXML(values map[string]interface{}, indent int) string {
	indentStr := strings.Repeat(" ", indent)
	childIndent := indent + 2

	var builder strings.Builder
	builder.WriteString(fmt.Sprintf(`%s<Record>
`, indentStr))
	for _, key := range sortedAnnotationKeys(values) {
		builder.WriteString(h.buildAnnotationPropertyValueXML(key, values[key], childIndent))
	}
	builder.WriteString(fmt.Sprintf(`%s</Record>
`, indentStr))
	return builder.String()
}

func (h *MetadataHandler) buildAnnotationPropertyValueXML(property string, value interface{}, indent int) string {
	indentStr := strings.Repeat(" ", indent)
	escapedProperty := escapeXML(property)

	if attrName, attrValue, ok := annotationPrimitiveAttribute(value); ok {
		return fmt.Sprintf(`%s<PropertyValue Property="%s" %s="%s" />
`, indentStr, escapedProperty, attrName, attrValue)
	}

	if collectionValues, ok := annotationCollectionValues(value); ok {
		var builder strings.Builder
		builder.WriteString(fmt.Sprintf(`%s<PropertyValue Property="%s">
`, indentStr, escapedProperty))
		builder.WriteString(h.buildAnnotationCollectionXML(collectionValues, indent+2))
		builder.WriteString(fmt.Sprintf(`%s</PropertyValue>
`, indentStr))
		return builder.String()
	}

	if recordValues, ok := annotationRecordValues(value); ok {
		var builder strings.Builder
		builder.WriteString(fmt.Sprintf(`%s<PropertyValue Property="%s">
`, indentStr, escapedProperty))
		builder.WriteString(h.buildAnnotationRecordXML(recordValues, indent+2))
		builder.WriteString(fmt.Sprintf(`%s</PropertyValue>
`, indentStr))
		return builder.String()
	}

	escapedValue := escapeXML(fmt.Sprintf("%v", value))
	return fmt.Sprintf(`%s<PropertyValue Property="%s" String="%s" />
`, indentStr, escapedProperty, escapedValue)
}

func (h *MetadataHandler) buildAnnotationValueElementXML(value interface{}, indent int) string {
	indentStr := strings.Repeat(" ", indent)

	if elementName, elementValue, ok := annotationPrimitiveAttribute(value); ok {
		return fmt.Sprintf(`%s<%s>%s</%s>
`, indentStr, elementName, elementValue, elementName)
	}

	if collectionValues, ok := annotationCollectionValues(value); ok {
		return h.buildAnnotationCollectionXML(collectionValues, indent)
	}

	if recordValues, ok := annotationRecordValues(value); ok {
		return h.buildAnnotationRecordXML(recordValues, indent)
	}

	escapedValue := escapeXML(fmt.Sprintf("%v", value))
	return fmt.Sprintf(`%s<String>%s</String>
`, indentStr, escapedValue)
}

func annotationPrimitiveAttribute(value interface{}) (string, string, bool) {
	if expr, ok := value.(map[string]interface{}); ok && len(expr) == 1 {
		for _, kind := range []string{"PropertyPath", "NavigationPropertyPath"} {
			if path, ok := expr["$"+kind].(string); ok {
				return kind, escapeXML(path), true
			}
		}
	}

	switch typed := value.(type) {
	case bool:
		return "Bool", strconv.FormatBool(typed), true
	case string:
		return "String", escapeXML(typed), true
	case int:
		return "Int", fmt.Sprintf("%d", typed), true
	case int8:
		return "Int", fmt.Sprintf("%d", typed), true
	case int16:
		return "Int", fmt.Sprintf("%d", typed), true
	case int32:
		return "Int", fmt.Sprintf("%d", typed), true
	case int64:
		return "Int", fmt.Sprintf("%d", typed), true
	case uint:
		return "Int", fmt.Sprintf("%d", typed), true
	case uint8:
		return "Int", fmt.Sprintf("%d", typed), true
	case uint16:
		return "Int", fmt.Sprintf("%d", typed), true
	case uint32:
		return "Int", fmt.Sprintf("%d", typed), true
	case uint64:
		return "Int", fmt.Sprintf("%d", typed), true
	case float32:
		return "Float", strconv.FormatFloat(float64(typed), 'g', -1, 32), true
	case float64:
		return "Float", strconv.FormatFloat(typed, 'g', -1, 64), true
	default:
		return "", "", false
	}
}

// escapeXML escapes special characters for XML output
func escapeXML(s string) string {
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	s = strings.ReplaceAll(s, "\"", "&quot;")
	s = strings.ReplaceAll(s, "'", "&apos;")
	return s
}

// vocabularyURI returns the canonical URI for a vocabulary namespace
func vocabularyURI(namespace string) string {
	// Standard OData vocabularies
	standardVocabularyURIs := map[string]string{
		"Org.OData.Aggregation.V1":   "https://oasis-tcs.github.io/odata-vocabularies/vocabularies/Org.OData.Aggregation.V1.xml",
		"Org.OData.Core.V1":          "https://oasis-tcs.github.io/odata-vocabularies/vocabularies/Org.OData.Core.V1.xml",
		"Org.OData.Capabilities.V1":  "https://oasis-tcs.github.io/odata-vocabularies/vocabularies/Org.OData.Capabilities.V1.xml",
		"Org.OData.Validation.V1":    "https://oasis-tcs.github.io/odata-vocabularies/vocabularies/Org.OData.Validation.V1.xml",
		"Org.OData.Measures.V1":      "https://oasis-tcs.github.io/odata-vocabularies/vocabularies/Org.OData.Measures.V1.xml",
		"Org.OData.Authorization.V1": "https://oasis-tcs.github.io/odata-vocabularies/vocabularies/Org.OData.Authorization.V1.xml",
	}

	if uri, ok := standardVocabularyURIs[namespace]; ok {
		return uri
	}

	// For custom vocabularies, use a generic pattern
	// Replace dots with slashes to create a reasonable URI
	return "urn:custom:vocabulary:" + namespace
}
