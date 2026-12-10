package main

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/formation-res/open-location-hub/internal/auth"
	"github.com/formation-res/open-location-hub/internal/config"
	"github.com/formation-res/open-location-hub/internal/httpapi/gen"
	"github.com/formation-res/open-location-hub/internal/mqtt"
	"github.com/formation-res/open-location-hub/internal/observability"
)

type mqttSubscriber interface {
	Subscribe(string, mqtt.MessageHandler) error
}

type mqttObservationProcessor interface {
	ProcessLocations(context.Context, []gen.Location) error
	ProcessProximities(context.Context, []gen.Proximity) error
}

func subscribeMQTTObservations(client mqttSubscriber, service mqttObservationProcessor, cfg config.Config) error {
	if cfg.Auth.ScopeBindingsFile != "" {
		for i, provider := range cfg.MQTTTrustedLocationProviders {
			topic := mqtt.TopicLocationPub(provider)
			if _, ok := mqtt.LocationPublicationProvider(topic); !ok {
				return fmt.Errorf("invalid trusted MQTT provider at entry %d", i+1)
			}
			principal := auth.TrustedMQTTWorkspacePrincipal(cfg, provider)
			if principal == nil {
				return fmt.Errorf("missing workspace binding for trusted MQTT provider at entry %d", i+1)
			}
			handler := mqttLocations(service, topic, principal)
			if err := client.Subscribe(topic, handler); err != nil {
				return fmt.Errorf("mqtt scoped location subscription failed: %w", err)
			}
		}
		// A proximity observation cannot explicitly name the workspace's asset.
		return nil
	}
	if err := client.Subscribe(mqtt.TopicLocationPubWildcard(), mqttLocations(service, "", nil)); err != nil {
		return fmt.Errorf("mqtt location subscription failed: %w", err)
	}
	if err := client.Subscribe(mqtt.TopicProximityWildcard(), mqttProximities(service)); err != nil {
		return fmt.Errorf("mqtt proximity subscription failed: %w", err)
	}
	return nil
}

func mqttLocations(service mqttObservationProcessor, exactTopic string, principal *auth.Principal) mqtt.MessageHandler {
	return func(ctx context.Context, topic string, payload []byte) error {
		provider, ok := mqtt.LocationPublicationProvider(topic)
		if !ok || (exactTopic != "" && topic != exactTopic) {
			return fmt.Errorf("invalid MQTT location publication topic")
		}
		locations, err := decodeMQTTObservationBatch[gen.Location](payload)
		if err != nil {
			return err
		}
		for i, location := range locations {
			if location.ProviderId != provider {
				return fmt.Errorf("MQTT location entry %d provider_id must match the topic", i+1)
			}
		}
		if principal != nil {
			ctx = auth.WithPrincipal(ctx, principal)
		}
		return service.ProcessLocations(observability.WithIngestTransport(ctx, "mqtt"), locations)
	}
}

func mqttProximities(service mqttObservationProcessor) mqtt.MessageHandler {
	return func(ctx context.Context, topic string, payload []byte) error {
		source, provider, ok := mqtt.ProximityPublicationIdentity(topic)
		if !ok {
			return fmt.Errorf("invalid MQTT proximity publication topic")
		}
		proximities, err := decodeMQTTObservationBatch[gen.Proximity](payload)
		if err != nil {
			return err
		}
		for i, observation := range proximities {
			if observation.ProviderId != provider || observation.Source != source {
				return fmt.Errorf("MQTT proximity entry %d source and provider_id must match the topic", i+1)
			}
		}
		return service.ProcessProximities(observability.WithIngestTransport(ctx, "mqtt"), proximities)
	}
}

func decodeMQTTObservationBatch[T any](payload []byte) ([]T, error) {
	if firstNonWhitespaceByte(payload) == '[' {
		var batch []T
		err := json.Unmarshal(payload, &batch)
		return batch, err
	}
	var observation T
	if err := json.Unmarshal(payload, &observation); err != nil {
		return nil, err
	}
	return []T{observation}, nil
}
