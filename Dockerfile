FROM docker.friedmicro-lab.org/base-slim
ARG ARTIFACT_PREFIX=""
ADD http://venom-artifacts.s3.friedmicro-lab.org/${ARTIFACT_PREFIX}automationstate/automationstate/artifact.tar.gz /artifact.tar.gz
RUN tar xzf /artifact.tar.gz -C / && rm /artifact.tar.gz && mv /automationstate /opt/automationstate

EXPOSE 10000
CMD ["/opt/automationstate"]
