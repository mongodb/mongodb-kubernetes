package architectures

import (
	"fmt"
	"slices"
	"strings"

	"github.com/mongodb/mongodb-kubernetes/pkg/util"
)

type DefaultArchitecture string

type ImageType string

const (
	ImageTypeUBI8     ImageType = "ubi8"
	ImageTypeUBI9     ImageType = "ubi9"
	ImageTypeUBI9Slim ImageType = "ubi9-slim"
)

func HasSupportedImageTypeSuffix(imageVersion string) (suffixFound bool, suffix string) {
	if strings.HasSuffix(imageVersion, string(ImageTypeUBI9Slim)) {
		return true, string(ImageTypeUBI9Slim)
	}
	if strings.HasSuffix(imageVersion, string(ImageTypeUBI8)) {
		return true, string(ImageTypeUBI8)
	}
	if strings.HasSuffix(imageVersion, string(ImageTypeUBI9)) {
		return true, string(ImageTypeUBI9)
	}
	return false, ""
}

const (
	ArchitectureAnnotation                           = "mongodb.com/v1.architecture"
	ContainerImageTypeAnnotation                     = "mongodb.com/v1.containerImageType"
	DefaultEnvArchitecture                           = "MDB_DEFAULT_ARCHITECTURE"
	DefaultEnvImageType                              = "MDB_DEFAULT_IMAGE_TYPE"
	Static                       DefaultArchitecture = "static"
	NonStatic                    DefaultArchitecture = "non-static"
	// StaticGA is internal. The internal switch or the architecture annotation selects it.
	StaticGA DefaultArchitecture = "static-ga"
	// StaticGAInternalEnv promotes the static default to static-ga.
	StaticGAInternalEnv = "MDB_STATIC_GA_INTERNAL"
	// MdbAssumeEnterpriseImage allows the customer to override the version image detection used by the operator to
	// set up the automation config.
	// true: always append the -ent suffix and assume enterprise
	// false: do not append the -ent suffix and assume community
	// default: false
	MdbAssumeEnterpriseImage = "MDB_ASSUME_ENTERPRISE_IMAGE"
)

// IsRunningStaticArchitecture checks whether the operator is running in static or non-static mode.
// This is either decided via an annotation per resource or per operator level.
// The resource annotation takes precedence. static-ga counts as static.
// A nil map is equivalent to an empty map except that no elements may be added.
func IsRunningStaticArchitecture(annotations map[string]string, defaultArchitecture DefaultArchitecture) bool {
	return GetArchitecture(annotations, defaultArchitecture) != NonStatic
}

func GetArchitecture(annotations map[string]string, defaultArchitecture DefaultArchitecture) DefaultArchitecture {
	if architecture := DefaultArchitecture(annotations[ArchitectureAnnotation]); isKnownArchitecture(architecture) {
		return architecture
	}
	if defaultArchitecture == Static || defaultArchitecture == StaticGA {
		return defaultArchitecture
	}
	return NonStatic
}

func isKnownArchitecture(architecture DefaultArchitecture) bool {
	return architecture == Static || architecture == NonStatic || architecture == StaticGA
}

// ParseDefaultArchitecture returns the operator default for the configured value. Only static and non-static are
// public values, so anything else falls back to non-static.
func ParseDefaultArchitecture(value string) DefaultArchitecture {
	if DefaultArchitecture(value) == Static {
		return Static
	}
	return NonStatic
}

// ApplyStaticGAOverride promotes the static default to static-ga when the internal switch is enabled.
func ApplyStaticGAOverride(defaultArchitecture DefaultArchitecture, enabled bool) DefaultArchitecture {
	if enabled && defaultArchitecture == Static {
		return StaticGA
	}
	return defaultArchitecture
}

// GetImageType returns the official MongoDB container image type: the ContainerImageTypeAnnotation, then the operator
// default, then ubi9 for static and ubi8 for non-static (MongoDB < 6.0.4 has no ubi9 builds).
func GetImageType(annotations map[string]string, defaultArchitecture DefaultArchitecture, defaultImageType ImageType) ImageType {
	if imageType := ImageType(annotations[ContainerImageTypeAnnotation]); IsSupportedImageType(imageType) {
		return imageType
	}

	if IsSupportedImageType(defaultImageType) {
		return defaultImageType
	}

	if IsRunningStaticArchitecture(annotations, defaultArchitecture) {
		return ImageTypeUBI9
	}
	return ImageTypeUBI8
}

// ValidateDatabaseImageType restricts static architecture to the UBI9 image family, because
// MongoDB binaries run inside the agent container, whose image is based on UBI9.
func ValidateDatabaseImageType(annotations map[string]string, defaultArchitecture DefaultArchitecture, defaultImageType ImageType) error {
	if IsRunningStaticArchitecture(annotations, defaultArchitecture) && GetImageType(annotations, defaultArchitecture, defaultImageType) == ImageTypeUBI8 {
		return fmt.Errorf("container image type %q is not supported with static architecture", ImageTypeUBI8)
	}
	return nil
}

func SupportedImageTypes() []ImageType {
	return []ImageType{ImageTypeUBI8, ImageTypeUBI9, ImageTypeUBI9Slim}
}

func IsSupportedImageType(imageType ImageType) bool {
	return slices.Contains(SupportedImageTypes(), imageType)
}

// ContainerImageTypeAnnotationWarning returns a user-facing warning when the ContainerImageTypeAnnotation is set to an
// unsupported value, or an empty string when there is nothing to warn about.
func ContainerImageTypeAnnotationWarning(annotations map[string]string) string {
	value, ok := annotations[ContainerImageTypeAnnotation]
	if !ok || IsSupportedImageType(ImageType(value)) {
		return ""
	}

	return fmt.Sprintf("Annotation %s=%q is ignored because the value is not supported (supported values: %s); the operator default image type is used instead", ContainerImageTypeAnnotation, value, supportedImageTypesString())
}

// ValidateDefaultImageType returns the default image type to use for the given configured value. An empty value means
// no default is configured and the architecture-specific default applies. An unsupported value is treated as empty
// and returns a non-empty warning describing the fallback.
func ValidateDefaultImageType(value string) (ImageType, string) {
	if value == "" || IsSupportedImageType(ImageType(value)) {
		return ImageType(value), ""
	}
	return "", fmt.Sprintf("Unsupported value %q for %s (supported values: %s); falling back to the architecture default (%q for static, %q for non-static)", value, DefaultEnvImageType, supportedImageTypesString(), ImageTypeUBI9, ImageTypeUBI8)
}

func supportedImageTypesString() string {
	supported := make([]string, 0, len(SupportedImageTypes()))
	for _, imageType := range SupportedImageTypes() {
		supported = append(supported, string(imageType))
	}
	return strings.Join(supported, ", ")
}

// GetMongoVersionForAutomationConfig returns the required version with potentially the suffix -ent.
// If we are in static containers architecture, we need the -ent suffix in case we are running the ea image.
// If not, the agent will try to change the version to reflect the non-enterprise image.
func GetMongoVersionForAutomationConfig(mongoDBImage, version string, forceEnterprise bool, architecture DefaultArchitecture) string {
	if architecture != Static && architecture != StaticGA {
		return version
	}
	// the image repo should be	either mongodb / mongodb-enterprise-server or mongodb / mongodb-community-server
	if strings.Contains(mongoDBImage, util.OfficialEnterpriseServerImageName) || forceEnterprise {
		if !strings.HasSuffix(version, "-ent") {
			version = version + "-ent"
		}
	}

	return version
}
