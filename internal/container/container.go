// Package container wires the application together.
//
// This is the one place that decides which adapters back the ports, which is why
// supporting another registry, another git host or another manifest format is a
// change to this file plus one new package.
package container

import (
	"context"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	awssqs "github.com/aws/aws-sdk-go-v2/service/sqs"
	"go.uber.org/dig"

	application "github.com/murasame29/image-updater/internal/application/updater"
	"github.com/murasame29/image-updater/internal/config"
	"github.com/murasame29/image-updater/internal/infrastructure/eventsource"
	githost "github.com/murasame29/image-updater/internal/infrastructure/githost/github"
	"github.com/murasame29/image-updater/internal/infrastructure/manifest/kustomize"
	sqssource "github.com/murasame29/image-updater/internal/infrastructure/queue/sqs"
	"github.com/murasame29/image-updater/internal/infrastructure/registry"
	ecradapter "github.com/murasame29/image-updater/internal/infrastructure/registry/ecr"
	ghcradapter "github.com/murasame29/image-updater/internal/infrastructure/registry/ghcr"
	"github.com/murasame29/image-updater/internal/infrastructure/registry/oci"
	"github.com/murasame29/image-updater/internal/infrastructure/ruleset"
	"github.com/murasame29/image-updater/internal/infrastructure/webhook"
	"github.com/murasame29/image-updater/internal/model"
	"github.com/murasame29/image-updater/pkg/lifecycle"
)

// The worker has to be startable by the process lifecycle.
var _ lifecycle.Application = (*application.Worker)(nil)

// BuildWorker assembles the event driven updater.
//
// Returns:
//
//	The worker to run, or an error naming the dependency that could not be built.
func BuildWorker(ctx context.Context, cfg config.Config) (*application.Worker, error) {
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to load the AWS configuration: %w", err)
	}

	c := dig.New()

	providers := []any{
		func() config.Config { return cfg },
		func() aws.Config { return awsCfg },
		provideFileConfig,
		provideRuleSet,
		provideMessageRenderer,
		provideMetadataResolver,
		provideKustomizePatcher,
		provideManifestDirectoryResolver,
		provideManifestPatcher,
		provideManifestRepository,
		provideEventDecoder,
		provideEventSource,
		provideService,
		provideEventHandler,
		provideWorker,
	}

	for _, provider := range providers {
		if err := c.Provide(provider); err != nil {
			return nil, fmt.Errorf("failed to register a provider: %w", err)
		}
	}

	var worker *application.Worker
	if err := c.Invoke(func(w *application.Worker) { worker = w }); err != nil {
		return nil, fmt.Errorf("failed to build the worker: %w", err)
	}

	return worker, nil
}

func provideFileConfig(cfg config.Config) (ruleset.FileConfig, error) {
	return ruleset.LoadFile(cfg.App.RulePath)
}

func provideRuleSet(file ruleset.FileConfig) model.RuleSet {
	return file.RuleSet
}

func provideMessageRenderer(file ruleset.FileConfig) (*application.MessageRenderer, error) {
	templates := application.MessageTemplates{
		PullRequestTitle: application.DefaultPullRequestTitleTemplate,
		PullRequestBody:  application.DefaultPullRequestBodyTemplate,
		CommitMessage:    application.DefaultCommitMessageTemplate,
	}
	if file.Messages.PullRequestTitle != nil {
		templates.PullRequestTitle = *file.Messages.PullRequestTitle
	}
	if file.Messages.PullRequestBody != nil {
		templates.PullRequestBody = *file.Messages.PullRequestBody
	}
	if file.Messages.CommitMessage != nil {
		templates.CommitMessage = *file.Messages.CommitMessage
	}

	return application.NewMessageRenderer(templates)
}

// provideMetadataResolver registers one resolver per supported registry.
//
// Reading the metadata is the OCI distribution API, which every registry serves,
// so a registry only brings its own authentication. ECR is registered only when
// the SQS source is on, because its events arrive through EventBridge and SQS.
func provideMetadataResolver(cfg config.Config, awsCfg aws.Config) model.MetadataResolver {
	username := cfg.GHCR.Username
	if username == "" {
		username = cfg.GitHub.Username
	}

	token := ""
	if cfg.GHCR.Auth == config.GHCRAuthPAT {
		token = cfg.GHCR.Token
	}

	resolvers := map[model.RegistryKind]model.MetadataResolver{
		ghcradapter.Kind: oci.NewClient(ghcradapter.NewAuthenticator(username, token)),
	}
	if cfg.App.HasSource(config.SourceSQS) {
		resolvers[ecradapter.Kind] = oci.NewClient(ecradapter.NewAuthenticator(ecr.NewFromConfig(awsCfg)))
	}

	return registry.NewRouter(resolvers)
}

func provideKustomizePatcher(cfg config.Config) kustomize.Patcher {
	return kustomize.NewPatcher(kustomize.WithIndent(cfg.App.ImageManifestIndent))
}

func provideManifestDirectoryResolver(patcher kustomize.Patcher) model.ManifestDirectoryResolver {
	return patcher
}

func provideManifestPatcher(patcher kustomize.Patcher) model.ManifestPatcher {
	return patcher
}

func provideManifestRepository(cfg config.Config) (model.ManifestRepository, error) {
	return githost.NewRepository(githost.Config{
		ApplicationID:  cfg.GitHub.ApplicationID,
		InstallationID: cfg.GitHub.InstallationID,
		Username:       cfg.GitHub.Username,
		PrivateKeyPath: cfg.GitHub.PrivateKeyPath,
		AuthorEmail:    cfg.GitHub.AuthorEmail,
		BaseBranch:     cfg.GitHub.BaseBranch,
		WorkDir:        cfg.App.WorkDir,
	})
}

// provideEventDecoder lets one queue carry the events of every registry: the
// GHCR decoder is strict about its schema and the ECR decoder takes the rest.
func provideEventDecoder() model.EventDecoder {
	return registry.DecoderChain{ghcradapter.Decoder{}, ecradapter.Decoder{}}
}

// provideEventSource builds the transports EVENT_SOURCES names. The webhook
// carries GHCR events only, so it does not need the chain.
func provideEventSource(cfg config.Config, awsCfg aws.Config, decoder model.EventDecoder) (model.EventSource, error) {
	var sources eventsource.Multi

	if cfg.App.HasSource(config.SourceSQS) {
		source, err := sqssource.NewSource(awssqs.NewFromConfig(awsCfg), decoder, sqssource.Config{
			QueueURL:          cfg.AWS.QueueURL,
			MaxMessages:       cfg.AWS.MaxMessages,
			VisibilityTimeout: cfg.AWS.VisibilityTimeout,
			WaitTime:          cfg.AWS.WaitTime,
			Concurrency:       cfg.App.Concurrency,
			PollInterval:      cfg.App.PollInterval,
		})
		if err != nil {
			return nil, err
		}
		sources = append(sources, source)
	}

	if cfg.App.HasSource(config.SourceWebhook) {
		source, err := webhook.NewSource(ghcradapter.Decoder{}, webhook.Config{
			Addr:      cfg.Webhook.Addr,
			Path:      cfg.Webhook.Path,
			Secret:    cfg.Webhook.Secret,
			QueueSize: cfg.Webhook.QueueSize,
			Workers:   cfg.App.Concurrency,
		})
		if err != nil {
			return nil, err
		}
		sources = append(sources, source)
	}

	return sources, nil
}

func provideService(
	cfg config.Config,
	rules model.RuleSet,
	resolver model.MetadataResolver,
	manifests model.ManifestRepository,
	directories model.ManifestDirectoryResolver,
	patcher model.ManifestPatcher,
	messages *application.MessageRenderer,
) (*application.Service, error) {
	return application.NewService(rules, resolver, manifests, directories, patcher, messages,
		application.WithImageLabelAnnotation(cfg.App.ImageLabelAnnotation),
	)
}

func provideEventHandler(service *application.Service) model.EventHandler {
	return service
}

func provideWorker(source model.EventSource, handler model.EventHandler) (*application.Worker, error) {
	return application.NewWorker(source, handler)
}
