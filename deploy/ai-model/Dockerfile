# An Ollama image that already contains one model, for running the AI on CPU
# with KubeAI (kubeai-up.sh --model-image). It is an ordinary image: any
# registry can hold it, a private one included, and a model pod downloads
# nothing when it starts. (Ollama itself cannot pull a large model from a plain
# registry: it needs one that redirects the download.)
#
# The build context is a folder with the model (*.gguf) and its Modelfile:
#
#   docker build -f deploy/ai-model/Dockerfile --build-arg MODEL=fa-consumer:q8 \
#     --provenance=false <folder> --output \
#     type=image,name=<registry>/fa-model-consumer:<tag>,compression=zstd,compression-level=1,push=true
#
# (Model weights hardly shrink: the default compression takes several times as
# long for the same size.)
#
# The Modelfile must keep the settings the model was made with (template,
# temperature, context window). Add the license text of the base model to the
# folder as LICENSE when you pass the image on.
ARG OLLAMA_VERSION=0.40.25
FROM ollama/ollama:${OLLAMA_VERSION} AS model
ARG MODEL
WORKDIR /src
COPY . .
# The GPU libraries (about 4.5 GB) are of no use on CPU.
RUN rm -rf /usr/lib/ollama/cuda_* /usr/lib/ollama/mlx_* /usr/lib/ollama/vulkan /usr/lib/ollama/include && \
    test -n "$MODEL" && \
    { ollama serve >/tmp/serve.log 2>&1 & } && \
    for i in $(seq 60); do ollama list >/dev/null 2>&1 && break; sleep 1; done && \
    ollama create "$MODEL" -f Modelfile && ollama show "$MODEL" >/dev/null && \
    mkdir -p /license && { cp LICENSE* /license/ 2>/dev/null || true; }

FROM ubuntu:24.04
COPY --from=model /usr/bin/ollama /usr/bin/ollama
COPY --from=model /usr/lib/ollama /usr/lib/ollama
COPY --from=model /license /license
COPY --from=model /root/.ollama/models /root/.ollama/models
ENV OLLAMA_HOST=0.0.0.0:11434
EXPOSE 11434
ENTRYPOINT ["/usr/bin/ollama"]
CMD ["serve"]
