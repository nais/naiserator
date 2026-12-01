package observability

import (
	"fmt"
	"testing"

	nais_io_v1 "github.com/nais/liberator/pkg/apis/nais.io/v1"
	nais_io_v1alpha1 "github.com/nais/liberator/pkg/apis/nais.io/v1alpha1"
	"github.com/nais/liberator/pkg/namegen"
	"github.com/nais/naiserator/pkg/naiserator/config"
	"github.com/nais/naiserator/pkg/resourcecreator/resource"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"
)

type observabilityTestConfig struct {
	observability config.Observability
}

func (c observabilityTestConfig) GetObservability() config.Observability {
	return c.observability
}

func TestCreateAutoInstrumentationTransport(t *testing.T) {
	tests := []struct {
		name             string
		runtime          string
		tracing          bool
		port             int
		httpPort         int
		tls              bool
		expectedPort     int
		expectedProtocol string
	}{
		{
			name:             "Python uses HTTP",
			runtime:          "python",
			port:             4317,
			httpPort:         4318,
			expectedPort:     4318,
			expectedProtocol: "http/protobuf",
		},
		{
			name:             "Python preserves TLS",
			runtime:          "python",
			port:             4317,
			httpPort:         4318,
			tls:              true,
			expectedPort:     4318,
			expectedProtocol: "http/protobuf",
		},
		{
			name:             "Python HTTP port is independent of the configured gRPC port",
			runtime:          "python",
			port:             55680,
			httpPort:         4318,
			expectedPort:     4318,
			expectedProtocol: "http/protobuf",
		},
		{
			name:             "Python uses custom HTTP port",
			runtime:          "python",
			port:             55680,
			httpPort:         8443,
			tls:              true,
			expectedPort:     8443,
			expectedProtocol: "http/protobuf",
		},
		{
			name:             "Java transport is unchanged",
			runtime:          "java",
			port:             4317,
			httpPort:         8443,
			expectedPort:     4317,
			expectedProtocol: "grpc",
		},
		{
			name:             "Node.js transport is unchanged",
			runtime:          "nodejs",
			port:             4317,
			httpPort:         8443,
			expectedPort:     4317,
			expectedProtocol: "grpc",
		},
		{
			name:             ".NET transport is unchanged",
			runtime:          "dotnet",
			port:             4317,
			httpPort:         8443,
			expectedPort:     4317,
			expectedProtocol: "grpc",
		},
		{
			name:             "Disabled Python auto-instrumentation does not affect manual tracing",
			runtime:          "python",
			tracing:          true,
			port:             4317,
			httpPort:         8443,
			expectedPort:     4317,
			expectedProtocol: "grpc",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app := nais_io_v1alpha1.Application{
				Name:      "my-app",
				Namespace: "my-namespace",
				Spec: nais_io_v1alpha1.ApplicationSpec{
					Observability: &nais_io_v1.Observability{
						AutoInstrumentation: &nais_io_v1.AutoInstrumentation{
							Enabled: !tt.tracing,
							Runtime: tt.runtime,
						},
						Tracing: &nais_io_v1.Tracing{Enabled: tt.tracing},
					},
				},
			}
			cfg := observabilityTestConfig{
				observability: config.Observability{
					Otel: config.Otel{
						Enabled: true,
						AutoInstrumentation: config.AutoInstrumentation{
							Enabled:   true,
							AppConfig: "nais-system/apps",
						},
						Collector: config.OtelCollector{
							Namespace: "nais-system",
							Service:   "opentelemetry-collector",
							Port:      tt.port,
							HTTPPort:  tt.httpPort,
							Protocol:  "grpc",
							TLS:       tt.tls,
							Labels:    []string{"app=opentelemetry"},
						},
					},
				},
			}
			ast := resource.NewAst()
			ast.Env = []corev1.EnvVar{
				{Name: otelExporterProtocol, Value: "grpc"},
				{Name: otelExporterEndpoint, Value: "http://old-collector:4317"},
			}

			require.NoError(t, Create(&app, ast, cfg))

			schema := "http"
			if tt.tls {
				schema = "https"
			}
			env := make(map[string]string)
			for _, e := range ast.Env {
				_, duplicate := env[e.Name]
				assert.False(t, duplicate, "duplicate environment variable %s", e.Name)
				env[e.Name] = e.Value
			}
			assert.Equal(t, tt.expectedProtocol, env[otelExporterProtocol])
			assert.Equal(t, fmt.Sprintf("%s://opentelemetry-collector.nais-system:%d", schema, tt.expectedPort), env[otelExporterEndpoint])
			assert.Equal(t, fmt.Sprintf("%t", !tt.tls), env[otelExporterInsecure])

			require.Len(t, ast.Operations, 1)
			require.IsType(t, &networkingv1.NetworkPolicy{}, ast.Operations[0].Resource)
			netpol := ast.Operations[0].Resource.(*networkingv1.NetworkPolicy)
			require.Len(t, netpol.Spec.Egress, 1)
			require.Len(t, netpol.Spec.Egress[0].Ports, 1)
			assert.Equal(t, intstr.FromInt(tt.expectedPort), *netpol.Spec.Egress[0].Ports[0].Port)
			assert.Equal(t, map[string]string{"app": "opentelemetry"}, netpol.Spec.Egress[0].To[0].PodSelector.MatchLabels)
			if !tt.tracing {
				assert.Equal(t, "nais-system/apps", ast.Annotations[autoInstrumentationInjectAnnotationPrefix+tt.runtime])
			}
			assert.Equal(t, tt.port, cfg.observability.Otel.Collector.Port)
			assert.Equal(t, tt.httpPort, cfg.observability.Otel.Collector.HTTPPort)
			assert.Equal(t, "grpc", cfg.observability.Otel.Collector.Protocol)
		})
	}
}

func TestOtelEndpointFromConfig(t *testing.T) {
	testCases := []struct {
		name             string
		collector        config.OtelCollector
		expectedEndpoint string
	}{
		{
			name: "TLS disabled",
			collector: config.OtelCollector{
				TLS:       false,
				Service:   "my-service",
				Namespace: "my-namespace",
				Port:      8080,
			},
			expectedEndpoint: "http://my-service.my-namespace:8080",
		},
		{
			name: "TLS enabled",
			collector: config.OtelCollector{
				TLS:       true,
				Service:   "my-service",
				Namespace: "my-namespace",
				Port:      8080,
			},
			expectedEndpoint: "https://my-service.my-namespace:8080",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			actualEndpoint := otelEndpointFromConfig(tc.collector)
			assert.Equal(t, tc.expectedEndpoint, actualEndpoint)
		})
	}
}

func TestOtelEnvVars(t *testing.T) {
	otel := config.Otel{
		Collector: config.OtelCollector{
			TLS:       false,
			Service:   "otelcol",
			Namespace: "system",
			Port:      8080,
			Protocol:  "grpc",
		},
	}

	destinations := []string{
		"destination1",
		"destination2",
	}

	existingEnvVars := []corev1.EnvVar{
		{
			Name:  "NAIS_APP_NAME",
			Value: "my-app",
		},
		{
			Name:  "NAIS_NAMESPACE",
			Value: "my-team",
		},
		{
			Name:  "OTEL_RESOURCE_ATTRIBUTES",
			Value: "service.name=foo,deployment.environment=production",
		},
		{
			Name:  "OTEL_OTHER_VAR",
			Value: "value",
		},
	}

	expectedEnvVars := []corev1.EnvVar{
		{
			Name:  "NAIS_APP_NAME",
			Value: "my-app",
		},
		{
			Name:  "NAIS_NAMESPACE",
			Value: "my-team",
		},
		{
			Name:  "OTEL_OTHER_VAR",
			Value: "value",
		},
		{
			Name:  "OTEL_SERVICE_NAME",
			Value: "my-app",
		},
		{
			Name:  "OTEL_RESOURCE_ATTRIBUTES",
			Value: "service.name=my-app,service.namespace=my-team,nais.backend=destination1;destination2,deployment.environment=production",
		},
		{
			Name:  "OTEL_EXPORTER_OTLP_ENDPOINT",
			Value: "http://otelcol.system:8080",
		},
		{
			Name:  "OTEL_EXPORTER_OTLP_PROTOCOL",
			Value: "grpc",
		},
		{
			Name:  "OTEL_EXPORTER_OTLP_INSECURE",
			Value: "true",
		},
	}

	actualEnvVars := OtelEnvVars("my-app", "my-team", existingEnvVars, destinations, otel)

	assert.Equal(t, expectedEnvVars, actualEnvVars)
}

func TestLabelsFromCollectorConfig(t *testing.T) {
	testCases := []struct {
		name           string
		collector      config.OtelCollector
		expectedLabels map[string]string
	}{
		{
			name: "Valid labels",
			collector: config.OtelCollector{
				Labels: []string{"key1=value1", "key2=value2", "key3=value3"},
			},
			expectedLabels: map[string]string{
				"key1": "value1",
				"key2": "value2",
				"key3": "value3",
			},
		},
		{
			name: "Invalid labels",
			collector: config.OtelCollector{
				Labels: []string{"key1=value1", "key2=value2", "key3"},
			},
			expectedLabels: map[string]string{
				"key1": "value1",
				"key2": "value2",
			},
		},
		{
			name: "Empty labels",
			collector: config.OtelCollector{
				Labels: []string{},
			},
			expectedLabels: map[string]string{},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			actualLabels := netpolLabelsFromCollectorConfig(tc.collector)
			assert.Equal(t, tc.expectedLabels, actualLabels)
		})
	}
}

func TestTracingNetpol(t *testing.T) {
	app := nais_io_v1alpha1.Application{
		Name:      "my-app",
		Namespace: "my-namespace",
		Spec: nais_io_v1alpha1.ApplicationSpec{
			Observability: &nais_io_v1.Observability{
				Tracing: &nais_io_v1.Tracing{
					Enabled: true,
				},
			},
		},
	}

	otel := config.Otel{
		Collector: config.OtelCollector{
			Labels:    []string{"key1=value1", "key2=value2", "key3=value3"},
			Namespace: "my-namespace",
			Port:      8080,
			Protocol:  "grcp",
			Service:   "my-service",
			TLS:       false,
		},
	}

	expectedName, err := namegen.ShortName(app.GetName()+"-"+"tracing", validation.DNS1035LabelMaxLength)
	assert.NoError(t, err)

	expectedObjectMeta := resource.CreateObjectMeta(&app)
	expectedObjectMeta.Name = expectedName

	expectedProtocolTCP := corev1.ProtocolTCP

	expectedNetworkPolicy := &networkingv1.NetworkPolicy{
		ObjectMeta: expectedObjectMeta,
		Kind:       "NetworkPolicy",
		APIVersion: "networking.k8s.io/v1",
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{
				MatchLabels: map[string]string{
					"app": "my-app",
				},
			},
			Egress: []networkingv1.NetworkPolicyEgressRule{
				{
					Ports: []networkingv1.NetworkPolicyPort{
						{
							Protocol: &expectedProtocolTCP,
							Port:     &intstr.IntOrString{IntVal: 8080},
						},
					},
					To: []networkingv1.NetworkPolicyPeer{
						{
							PodSelector: &metav1.LabelSelector{
								MatchLabels: map[string]string{
									"key1": "value1",
									"key2": "value2",
									"key3": "value3",
								},
							},
							NamespaceSelector: &metav1.LabelSelector{
								MatchLabels: map[string]string{
									"kubernetes.io/metadata.name": "my-namespace",
								},
							},
						},
					},
				},
			},
			PolicyTypes: []networkingv1.PolicyType{
				networkingv1.PolicyTypeEgress,
			},
		},
	}

	actualNetworkPolicy, err := otelNetpol(&app, otel)
	assert.NoError(t, err)
	assert.Equal(t, expectedNetworkPolicy, actualNetworkPolicy)
}

func TestLogLabels(t *testing.T) {
	tests := []struct {
		name           string
		obs            *nais_io_v1.Observability
		cfg            config.Logging
		expectedLabels map[string]string
		expectedError  error
	}{
		{
			name: "Enabled with multiple destinations",
			obs: &nais_io_v1.Observability{
				Logging: &nais_io_v1.Logging{
					Enabled: true,
					Destinations: []nais_io_v1.LogDestination{
						{
							ID: "destination1",
						},
						{
							ID: "destination2",
						},
					},
				},
			},
			cfg: config.Logging{
				Destinations: []string{"destination1", "destination2"},
			},
			expectedLabels: map[string]string{
				"logs.nais.io/flow-default":      "false",
				"logs.nais.io/flow-destination1": "true",
				"logs.nais.io/flow-destination2": "true",
			},
			expectedError: nil,
		},
		{
			name: "Disabled",
			obs: &nais_io_v1.Observability{
				Logging: &nais_io_v1.Logging{
					Enabled: false,
				},
			},
			cfg: config.Logging{
				Destinations: []string{"destination1", "destination2"},
			},
			expectedLabels: map[string]string{
				"logs.nais.io/flow-default": "false",
			},
			expectedError: nil,
		},
		{
			name: "Invalid destination",
			obs: &nais_io_v1.Observability{
				Logging: &nais_io_v1.Logging{
					Enabled: true,
					Destinations: []nais_io_v1.LogDestination{
						{
							ID: "destination1",
						},
					},
				},
			},
			cfg: config.Logging{
				Destinations: []string{"destination2"},
			},
			expectedLabels: nil,
			expectedError:  fmt.Errorf("logging destination %q does not exist in cluster", "destination1"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			actualLabels, err := logLabels(tt.obs, tt.cfg)

			assert.Equal(t, tt.expectedError, err)
			assert.Equal(t, tt.expectedLabels, actualLabels)
		})
	}
}

func TestOtelAutoInstrumentAnnotations(t *testing.T) {
	app := nais_io_v1alpha1.Application{
		Name:      "my-app",
		Namespace: "my-namespace",
		Spec: nais_io_v1alpha1.ApplicationSpec{
			Observability: &nais_io_v1.Observability{
				AutoInstrumentation: &nais_io_v1.AutoInstrumentation{
					Enabled: true,
					Runtime: "java",
				},
			},
		},
	}

	otel := config.Otel{
		AutoInstrumentation: config.AutoInstrumentation{
			AppConfig: "system-namespace/my-config",
		},
	}

	expectedAnnotations := map[string]string{
		"instrumentation.opentelemetry.io/inject-java":     "system-namespace/my-config",
		"instrumentation.opentelemetry.io/container-names": "my-app",
	}

	actualAnnotations := otelAutoInstrumentAnnotations(&app, otel)

	assert.Equal(t, expectedAnnotations, actualAnnotations)
}

func TestOtelAutoInstrumentationDestinations(t *testing.T) {
	tests := []struct {
		name          string
		source        Source
		otel          config.Otel
		expectedDest  []string
		expectedError error
	}{
		{
			name: "Valid destinations",
			source: &nais_io_v1alpha1.Application{
				Spec: nais_io_v1alpha1.ApplicationSpec{
					Observability: &nais_io_v1.Observability{
						AutoInstrumentation: &nais_io_v1.AutoInstrumentation{
							Destinations: []nais_io_v1.AutoInstrumentationDestination{
								{ID: "destination1"},
								{ID: "destination2"},
							},
						},
					},
				},
			},
			otel: config.Otel{
				Destinations: []string{"destination1", "destination2"},
			},
			expectedDest:  []string{"destination1", "destination2"},
			expectedError: nil,
		},
		{
			name: "Invalid destination",
			source: &nais_io_v1alpha1.Application{
				Spec: nais_io_v1alpha1.ApplicationSpec{
					Observability: &nais_io_v1.Observability{
						AutoInstrumentation: &nais_io_v1.AutoInstrumentation{
							Destinations: []nais_io_v1.AutoInstrumentationDestination{
								{ID: "destination1"},
							},
						},
					},
				},
			},
			otel: config.Otel{
				Destinations: []string{"destination2"},
			},
			expectedDest:  nil,
			expectedError: fmt.Errorf("auto-instrumentation destination %q does not exist in cluster", "destination1"),
		},
		{
			name: "No destinations",
			source: &nais_io_v1alpha1.Application{
				Spec: nais_io_v1alpha1.ApplicationSpec{
					Observability: &nais_io_v1.Observability{
						AutoInstrumentation: &nais_io_v1.AutoInstrumentation{
							Destinations: []nais_io_v1.AutoInstrumentationDestination{},
						},
					},
				},
			},
			otel: config.Otel{
				Destinations: []string{},
			},
			expectedDest:  []string{},
			expectedError: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			actualDest, err := otelAutoInstrumentationDestinations(tt.source, tt.otel)

			assert.Equal(t, tt.expectedError, err)
			assert.Equal(t, tt.expectedDest, actualDest)
		})
	}
}
