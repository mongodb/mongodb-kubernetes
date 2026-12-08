package construct

import (
	corev1 "k8s.io/api/core/v1"
)

// In static-ga, mongod/mongos run in the `mongod` container as children of the mongodb-proxy, and the agent in
// the `mongodb-agent` container drives them over HTTP on a Unix socket (see the agent setting mongodProxyAddress).
const (
	// MongodbProxyAddress is the Unix socket the agent uses to reach the proxy. The socket is created mode 0666
	// because a Pod under managedSecurityContext can run the two containers as different UIDs with no shared
	// group. ValidateStaticGAPod requires the same UID in every other case, so different UIDs are possible only
	// with X.509 internal cluster authentication, which reads no keyfile.
	// The socket volume is mounted only in the Agent and database containers.
	// Authors who can override the Pod template are trusted to control the database process.
	MongodbProxyAddress = "unix://" + mongodbProxySocketPath

	mongodbProxySocketVolumeName = "mongodb-proxy-socket"
	mongodbProxySocketDir        = "/var/run/mongodb-proxy"
	mongodbProxySocketPath       = mongodbProxySocketDir + "/proxy.sock"

	mongodbProxyVolumeName = "mongodb-proxy"
	// The proxy image is mounted here, read-only, and contains only the binary.
	mongodbProxyMountPath  = "/mnt/proxy"
	mongodbProxyBinaryPath = mongodbProxyMountPath + "/proxy"

	// The agent image carries the database tools in /tools. The proxy starts mongod, so the agent
	// needs no mongod path, only the tools path.
	agentToolsPath       = "/tools"
	mongodbToolsPathFlag = "mongodbToolsPath"

	// mongodProxyAddressFlag is the native settings key for the proxy socket. The database Agent reads it from
	// the generated automation-agent.conf, so agent-launcher.sh does not pass it on the command line.
	mongodProxyAddressFlag = "mongodProxyAddress"
)

// imageVolume mounts an OCI image as a volume with the pull policy the operator applies to every image.
func imageVolume(name, reference string, pullPolicy corev1.PullPolicy) corev1.Volume {
	return corev1.Volume{
		Name: name,
		VolumeSource: corev1.VolumeSource{
			Image: &corev1.ImageVolumeSource{
				Reference:  reference,
				PullPolicy: pullPolicy,
			},
		},
	}
}

// mongodbProxySocketVolume holds only the socket file.
func mongodbProxySocketVolume() corev1.Volume {
	return corev1.Volume{
		Name: mongodbProxySocketVolumeName,
		VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{},
		},
	}
}

func mongodbProxySocketMount() corev1.VolumeMount {
	return corev1.VolumeMount{Name: mongodbProxySocketVolumeName, MountPath: mongodbProxySocketDir}
}

func readOnlyMount(name, path string) corev1.VolumeMount {
	return corev1.VolumeMount{Name: name, MountPath: path, ReadOnly: true}
}
