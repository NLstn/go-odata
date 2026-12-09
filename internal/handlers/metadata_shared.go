package handlers

import (
	"sort"

	"github.com/nlstn/go-odata/internal/metadata"
)

type navigationBinding struct {
	path   string
	target string
}

type namedEnumDefinition struct {
	name string
	info *enumTypeInfo
}

type namedTypeDefinition struct {
	name string
	info *typeDefinitionInfo
}

func (h *MetadataHandler) navigationBindings(model metadataModel, entityMeta *metadata.EntityMetadata) []navigationBinding {
	bindings := make([]navigationBinding, 0, len(entityMeta.Properties))
	for _, prop := range entityMeta.Properties {
		if prop.IsNavigationProp {
			targetEntitySet := model.getEntitySetNameForType(prop.NavigationTarget)
			bindings = append(bindings, navigationBinding{
				path:   prop.JsonName,
				target: targetEntitySet,
			})
		}

		// For complex type properties, include navigation bindings for navigation properties
		// nested within the complex type using paths like "AddressProp/NavProp".
		if prop.IsComplexType && len(prop.ComplexTypeFields) > 0 {
			for _, complexField := range uniqueComplexTypeProps(prop.ComplexTypeFields) {
				if complexField.IsNavigationProp {
					targetEntitySet := model.getEntitySetNameForType(complexField.NavigationTarget)
					bindings = append(bindings, navigationBinding{
						path:   prop.JsonName + "/" + complexField.JsonName,
						target: targetEntitySet,
					})
				}
			}
		}
	}
	return bindings
}

func (h *MetadataHandler) sortedEnumDefinitions(model metadataModel) []namedEnumDefinition {
	enumDefinitions := model.collectEnumDefinitions()
	if len(enumDefinitions) == 0 {
		return nil
	}

	enumNames := make([]string, 0, len(enumDefinitions))
	for name := range enumDefinitions {
		enumNames = append(enumNames, name)
	}
	sort.Strings(enumNames)

	sorted := make([]namedEnumDefinition, 0, len(enumNames))
	for _, name := range enumNames {
		info := enumDefinitions[name]
		if info == nil || len(info.Members) == 0 {
			continue
		}
		sorted = append(sorted, namedEnumDefinition{
			name: name,
			info: info,
		})
	}

	return sorted
}

func (h *MetadataHandler) sortedTypeDefinitions(model metadataModel) []namedTypeDefinition {
	typeDefinitions := model.collectTypeDefinitions()
	if len(typeDefinitions) == 0 {
		return nil
	}

	names := make([]string, 0, len(typeDefinitions))
	for name := range typeDefinitions {
		names = append(names, name)
	}
	sort.Strings(names)

	sorted := make([]namedTypeDefinition, 0, len(names))
	for _, name := range names {
		info := typeDefinitions[name]
		if info == nil {
			continue
		}
		sorted = append(sorted, namedTypeDefinition{
			name: name,
			info: info,
		})
	}

	return sorted
}

func (h *MetadataHandler) propertyEdmType(model metadataModel, prop *metadata.PropertyMetadata) string {
	if prop.IsStringCollection {
		return "Edm.String"
	}
	if prop.IsEnum && prop.EnumTypeName != "" {
		return model.qualifiedTypeName(prop.EnumTypeName)
	}
	if prop.IsUntyped {
		return "Edm.Untyped"
	}
	if prop.IsTypeDefinition && prop.TypeDefinitionName != "" {
		return model.qualifiedTypeName(prop.TypeDefinitionName)
	}
	if prop.IsComplexType {
		if name := complexTypeGoName(prop); name != "" {
			return model.qualifiedTypeName(name)
		}
	}
	if prop.EdmType != "" {
		return string(prop.EdmType)
	}
	return getEdmType(prop.Type)
}

func (h *MetadataHandler) propertyNullable(prop *metadata.PropertyMetadata) (value bool, include bool) {
	if prop.IsStringCollection {
		return false, true // collection nullability describes its individual string items
	}
	if prop.Nullable != nil {
		return *prop.Nullable, true
	}
	if !prop.IsRequired && !prop.IsKey {
		return true, true
	}
	return false, false
}
